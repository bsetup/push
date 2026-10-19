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
	// Политика вытеснения — раньше сборки: на Redis, который был недоступен
	// при старте, она ещё не проверена.
	_, cancel, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	cancel()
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
		gone, more, err := s.collectBodyBatch(ctx, registry, deadline)
		removed += gone
		if err != nil || !more {
			return removed, err
		}
	}
}

// collectBodyBatch — одна порция collectBodies, своей операцией со сроком
// store.op_timeout.
func (s *Store) collectBodyBatch(ctx context.Context, registry, deadline string) (removed int, more bool, err error) {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()

	keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key: registry, ByScore: true, Start: "-inf", Stop: deadline, Offset: 0, Count: gcBatch,
	}).Result()
	if err != nil {
		return 0, false, fmt.Errorf("чтение реестра сообщений: %w", err)
	}
	if len(keys) == 0 {
		return 0, false, nil
	}
	gone, err := s.client.Del(ctx, keys...).Result()
	if err != nil {
		return 0, false, fmt.Errorf("удаление протухших сообщений: %w", err)
	}
	if err := s.client.ZRem(ctx, registry, toMembers(keys)...).Err(); err != nil {
		return int(gone), false, fmt.Errorf("очистка реестра сообщений: %w", err)
	}
	return int(gone), len(keys) == gcBatch, nil
}

// collectIndexes убирает индексы каналов без активности целиком и подрезает
// голову у остальных. Оба правила идут по реестру индексов: поиск ключей по
// образцу (SCAN) обходил бы всё пространство ключей инстанса, общего с шиной,
// присутствием и телами сообщений.
func (s *Store) collectIndexes(ctx context.Context, now time.Time) error {
	registry := s.channelRegistryKey()
	silent := strconv.FormatInt(now.Add(-s.channelTTL).Unix(), 10)

	for {
		more, err := s.dropSilentBatch(ctx, registry, silent)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}

	horizon, ok := horizon(now.Add(-s.messageTTL))
	if !ok {
		return nil
	}
	// Реестр здесь только читается, поэтому страницы не съезжают: живые
	// индексы из выборки не исчезают, а опустевший ZSET Redis удалит сам — его
	// запись в реестре доживёт до собственного channel_ttl и уйдёт правилом
	// выше.
	for offset := int64(0); ; offset += gcBatch {
		more, err := s.trimBatch(ctx, registry, silent, horizon.String(), offset)
		if err != nil || !more {
			return err
		}
	}
}

// dropSilentBatch — одна порция удаления молчащих индексов, своей операцией
// со сроком store.op_timeout.
func (s *Store) dropSilentBatch(ctx context.Context, registry, silent string) (more bool, err error) {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()

	keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key: registry, ByScore: true, Start: "-inf", Stop: "(" + silent, Offset: 0, Count: gcBatch,
	}).Result()
	if err != nil {
		return false, fmt.Errorf("чтение реестра индексов: %w", err)
	}
	if len(keys) == 0 {
		return false, nil
	}
	if s.gcPause != nil {
		s.gcPause(keys)
	}
	// Ключи реестра идут в KEYS скрипта: Redis исполняет его целиком, не
	// перемежая другими командами, и запись, успевшая между выборкой и
	// удалением, видна скрипту новым рангом в реестре.
	dropped, err := dropSilentScript.Run(ctx, s.client, append([]string{registry}, keys...), silent).Int()
	if err != nil {
		return false, fmt.Errorf("удаление индексов каналов без активности: %w", err)
	}
	// Порция, из которой не ушло ни одного индекса, — каждый её канал ожил;
	// ранг у них теперь свежий, и в следующую выборку они не попадут, но и
	// крутить цикл на них незачем.
	return len(keys) == gcBatch && dropped > 0, nil
}

// trimBatch — одна порция подрезки головы живых индексов.
func (s *Store) trimBatch(ctx context.Context, registry, silent, horizon string, offset int64) (more bool, err error) {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()

	keys, err := s.client.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key: registry, ByScore: true, Start: silent, Stop: "+inf", Offset: offset, Count: gcBatch,
	}).Result()
	if err != nil {
		return false, fmt.Errorf("чтение реестра индексов: %w", err)
	}
	if len(keys) == 0 {
		return false, nil
	}
	pipe := s.client.Pipeline()
	for _, key := range keys {
		pipe.ZRemRangeByLex(ctx, key, "-", "("+horizon)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return false, fmt.Errorf("удаление протухших ссылок индекса: %w", err)
	}
	return len(keys) == gcBatch, nil
}

// dropSilentScript удаляет индексы каналов, молчащих дольше channel_ttl, с
// перепроверкой ранга в реестре. Выборка и удаление двумя командами теряли
// запись, успевшую между ними: Append продлевает ранг индекса в реестре в той
// же транзакции, что пишет ссылку, но DEL о нём не знал и уносил индекс вместе
// со свежей ссылкой (П5-07). KEYS[1] — реестр индексов, остальные — индексы
// выборки; ARGV[1] — горизонт молчания в секундах. Отвечает числом удалённых.
var dropSilentScript = goredis.NewScript(`
	local silent = tonumber(ARGV[1])
	local dropped = 0
	for i = 2, #KEYS do
		local rank = redis.call('ZSCORE', KEYS[1], KEYS[i])
		if rank and tonumber(rank) < silent then
			redis.call('DEL', KEYS[i])
			redis.call('ZREM', KEYS[1], KEYS[i])
			dropped = dropped + 1
		end
	end
	return dropped
`)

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
