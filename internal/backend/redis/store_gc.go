package redis

import (
	"context"
	"fmt"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/protocol"
)

// gcBatch — сколько записей реестра сборщик берёт за раз. Проход по всему
// реестру одной командой означал бы ответ произвольного размера и блокировку
// Redis на время его сборки: он однопоточный, и длинная команда задерживает
// всех остальных.
const gcBatch = 500

// CollectGarbage удаляет протухшее и возвращает число удалённых тел сообщений
// (ADR-0008). Три правила, каждое опирается на то, что старшие цифры mid —
// реальное время создания:
//
//   - тело живёт ровно свой expiry;
//   - ссылки старше message_ttl уходят диапазоном по mid — тела за ними уже
//     не существует, потому что expiry ограничен тем же потолком;
//   - индекс канала, в который дольше channel_ttl никто не писал, уходит
//     целиком. TTL индекса при этом продлевается активностью — в отличие от
//     оригинала, который его не продлевал и раз в сутки терял историю
//     активного канала разом.
//
// Судит о протухании драйвер по своим часам, а не TTL ключей: у Redis TTL
// здесь роль уборщика — он подчищает за процессом, который сборку мусора не
// выполнил вовсе.
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	now := s.now()

	removed, err := s.collectBodies(ctx, now)
	if err != nil {
		return removed, err
	}
	if err := s.collectIndexes(ctx, now); err != nil {
		return removed, err
	}
	return removed, nil
}

// collectBodies удаляет тела, чей срок вышел, и вычищает их из реестра. Счёт
// ведётся по ответу DEL, а не по числу записей реестра: тело могло уйти раньше
// по TTL, и считать его удалённым сборщик не вправе.
func (s *Store) collectBodies(ctx context.Context, now time.Time) (int, error) {
	registry := s.bodyRegistryKey()
	deadline := strconv.FormatInt(now.Unix(), 10)

	removed := 0
	for {
		keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
			Key: registry, ByScore: true, Start: "-inf", Stop: deadline, Offset: 0, Count: gcBatch,
		}).Result()
		if err != nil {
			return removed, fmt.Errorf("чтение реестра сообщений: %w", err)
		}
		if len(keys) == 0 {
			return removed, nil
		}

		gone, err := s.client.Del(ctx, keys...).Result()
		if err != nil {
			return removed, fmt.Errorf("удаление протухших сообщений: %w", err)
		}
		removed += int(gone)
		if err := s.client.ZRem(ctx, registry, toMembers(keys)...).Err(); err != nil {
			return removed, fmt.Errorf("очистка реестра сообщений: %w", err)
		}
		if len(keys) < gcBatch {
			return removed, nil
		}
	}
}

// collectIndexes убирает индексы каналов без активности целиком и подрезает
// голову у остальных. Оба правила идут по реестру индексов: поиск ключей по
// образцу (SCAN) обходил бы всё пространство ключей инстанса, общего с шиной,
// присутствием и телами сообщений.
func (s *Store) collectIndexes(ctx context.Context, now time.Time) error {
	registry := s.channelRegistryKey()
	silent := strconv.FormatInt(now.Add(-s.channelTTL).Unix(), 10)

	for {
		keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
			Key: registry, ByScore: true, Start: "-inf", Stop: "(" + silent, Offset: 0, Count: gcBatch,
		}).Result()
		if err != nil {
			return fmt.Errorf("чтение реестра индексов: %w", err)
		}
		if len(keys) == 0 {
			break
		}
		if err := s.client.Del(ctx, keys...).Err(); err != nil {
			return fmt.Errorf("удаление индексов каналов без активности: %w", err)
		}
		if err := s.client.ZRem(ctx, registry, toMembers(keys)...).Err(); err != nil {
			return fmt.Errorf("очистка реестра индексов: %w", err)
		}
		if len(keys) < gcBatch {
			break
		}
	}

	horizon, ok := horizon(now.Add(-s.messageTTL))
	if !ok {
		return nil
	}
	for offset := int64(0); ; offset += gcBatch {
		// Реестр здесь только читается, поэтому страницы не съезжают: живые
		// индексы из выборки не исчезают, а опустевший ZSET Redis удалит сам —
		// его запись в реестре доживёт до собственного channel_ttl и уйдёт
		// правилом выше.
		keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
			Key: registry, ByScore: true, Start: silent, Stop: "+inf", Offset: offset, Count: gcBatch,
		}).Result()
		if err != nil {
			return fmt.Errorf("чтение реестра индексов: %w", err)
		}
		if len(keys) == 0 {
			return nil
		}

		pipe := s.client.Pipeline()
		for _, key := range keys {
			pipe.ZRemRangeByLex(ctx, key, "-", "("+horizon.String())
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("удаление протухших ссылок индекса: %w", err)
		}
		if len(keys) < gcBatch {
			return nil
		}
	}
}

// toMembers переводит список ключей в аргументы ZREM: члены реестра — это сами
// ключи, и второго представления у них нет.
func toMembers(keys []string) []any {
	members := make([]any, len(keys))
	for i, key := range keys {
		members[i] = key
	}
	return members
}

// horizon — mid начала указанной секунды: граница диапазонного запроса
// сборщика мусора (ADR-0008). До эпохи Unix границы не существует — тогда
// чистить нечего и правило пропускается.
func horizon(at time.Time) (protocol.MessageID, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return protocol.MessageID{}, false
	}
	return id, true
}
