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

// Порции ограничивают размер ответа и время блокировки Redis:
// длинная команда задерживает остальные операции.
const gcBatch = 500

func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	_, cancel, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	cancel()
	now := s.now()

	removed := 0
	var errs []error
	for _, tenant := range s.writtenTenants() {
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
	s.forget(now)
	return removed, errors.Join(errs...)
}

func (s *Store) collectTenant(ctx context.Context, now time.Time, tenant string) (int, error) {
	removed, err := s.collectBodies(ctx, now, tenant)
	if err != nil {
		return removed, err
	}
	return removed, s.collectIndexes(ctx, now, tenant)
}

// collectBodies считает удаления по DEL: тело могло уже исчезнуть по TTL.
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
	// Публикация может сдвинуть страницы; пропущенное подрежется позже,
	// а Since отбрасывает протухшее при чтении.
	for offset := int64(0); ; offset += gcBatch {
		more, err := s.trimBatch(ctx, registry, silent, horizon.String(), offset)
		if err != nil || !more {
			return err
		}
	}
}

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
	dropped, err := dropSilentScript.Run(ctx, s.client, append([]string{registry}, keys...), silent).Int()
	if err != nil {
		return false, fmt.Errorf("удаление индексов каналов без активности: %w", err)
	}
	// Без удалений все каналы порции ожили: повторять выборку незачем.
	return len(keys) == gcBatch && dropped > 0, nil
}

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

// dropSilentScript перепроверяет ранг атомарно: публикация между
// выборкой и удалением могла продлить индекс.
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

func toMembers(keys []string) []any {
	members := make([]any, len(keys))
	for i, key := range keys {
		members[i] = key
	}
	return members
}

// horizon отвечает false до эпохи Unix: правило пропускается.
func horizon(at time.Time) (protocol.MessageID, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return protocol.MessageID{}, false
	}
	return id, true
}
