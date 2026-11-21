package redis

import (
	"context"
	"errors"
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

// CollectGarbage удаляет протухшее и возвращает число удалённых тел сообщений.
// Три правила те же, что у memory.Store.CollectGarbage (ADR-0008); здесь они
// идут по реестрам ключей (ADR-0025) каждого арендатора из реестра арендаторов
// сборщика (store_tenants.go, ADR-0082). О протухании судят часы драйвера, а
// не TTL ключей: TTL Redis подчищает за процессом, который сборку мусора не
// выполнил. Отказ у одного арендатора обход остальных не прерывает: в Redis
// Cluster слоты арендаторов — на разных мастерах, и недоступность одного не
// повод копить историю на остальных.
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	// Сначала готовность хранилища (политика вытеснения): на Redis,
	// недоступном при старте, она ещё не проверена.
	_, cancel, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	cancel()
	now := s.now()

	tenants, err := s.tenants(ctx)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	removed := 0
	var errs []error
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			break
		}
		gone, err := s.collectTenant(ctx, now, tenant)
		removed += gone
		if err != nil {
			errs = append(errs, fmt.Errorf("сборка мусора арендатора %q: %w", tenant, err))
		}
	}
	// Вычёркивание — после обхода: арендатора, чья история протухла, сборщик
	// успевает обойти последний раз.
	if err := s.forgetStale(ctx, now); err != nil {
		errs = append(errs, fmt.Errorf("сборка мусора: %w", err))
	}
	return removed, errors.Join(errs...)
}

// collectTenant — сборка мусора одного арендатора: тела, затем индексы.
func (s *Store) collectTenant(ctx context.Context, now time.Time, tenant string) (int, error) {
	removed, err := s.collectBodies(ctx, now, tenant)
	if err != nil {
		return removed, err
	}
	return removed, s.collectIndexes(ctx, now, tenant)
}

// collectBodies удаляет тела, чей срок вышел, и вычищает их из реестра. Счёт
// ведётся по ответу DEL, а не по числу записей реестра: тело могло уйти раньше
// по TTL, и считать его удалённым сборщик не вправе.
func (s *Store) collectBodies(ctx context.Context, now time.Time, tenant string) (int, error) {
	registry := s.bodyRegistryKey(tenant)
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
// образцу (SCAN) обходил бы всё пространство ключей сервера Redis, общего с
// шиной, присутствием и телами сообщений.
func (s *Store) collectIndexes(ctx context.Context, now time.Time, tenant string) error {
	registry := s.channelRegistryKey(tenant)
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
	// Если из порции не ушло ни одного индекса, каждый её канал ожил: ранг у
	// них свежий, и в следующую выборку они не попадут, а крутить цикл на них
	// незачем.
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
// перепроверкой ранга в реестре. Выборка и затем DEL двумя командами теряли бы
// запись, успевшую между ними: партия продлевает ранг индекса в реестре тем
// же скриптом, что пишет ссылку, а DEL о ранге не знал бы и уносил индекс
// вместе со свежей ссылкой. KEYS[1] — реестр индексов, остальные — индексы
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

// horizon — граница диапазона сборщика, см. memory.horizon (ADR-0008). До
// эпохи Unix границы нет: правило пропускается.
func horizon(at time.Time) (protocol.MessageID, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return protocol.MessageID{}, false
	}
	return id, true
}
