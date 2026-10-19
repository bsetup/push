package redis

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/protocol"
)

// Выдача mid (ADR-0002): счётчик арендатора и секунда сервера одним скриптом.
// Сборка драйвера — в store.go, запись сообщения — в store_append.go.

// nextIDScript — вся выдача mid одним скриптом, поэтому она атомарна: Redis
// исполняет EVAL целиком, не перемежая его другими командами. Секунду скрипт
// берёт у сервера (redis.call('TIME')), а не у вызывающего инстанса — так
// расхождение часов в кластере не нарушает порядок mid (ADR-0002); подменённые
// часы приходят аргументом и нужны только контрактному набору.
//
// Сравнение с записанной секундой — та самая защита от перевода часов назад:
// секундная часть замирает на предыдущем максимуме, а монотонность держит
// счётчик (FR-32). Срока у ключа счётчика нет сознательно: протухни он —
// счётчик начался бы заново, и выданные клиентам курсоры оказались бы в
// будущем относительно новых mid.
var nextIDScript = goredis.NewScript(`
	local now = tonumber(ARGV[1])
	if now < 0 then
		now = tonumber(redis.call('TIME')[1])
	end
	local last = tonumber(redis.call('HGET', KEYS[1], 's'))
	if last ~= nil and last > now then
		now = last
	end
	local counter = redis.call('HINCRBY', KEYS[1], 'n', 1)
	redis.call('HSET', KEYS[1], 's', now)
	return {now, counter}
`)

// NextID выдаёт очередной идентификатор арендатора (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	defer cancel()

	raw, err := nextIDScript.Run(ctx, s.client, []string{s.counterKey(tenant)}, s.midSecond()).Result()
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	sec, counter, err := scriptPair(raw)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	if counter < 0 {
		return protocol.MessageID{}, fmt.Errorf("счётчик арендатора %q испорчен: %d", tenant, counter)
	}

	id, err := protocol.NewMessageID(time.Unix(sec, 0), uint64(counter))
	if err != nil {
		// Счётчик арендатора исчерпан. Испорченный mid хуже отказа: он сломал
		// бы докачку у всех клиентов арендатора разом, поэтому отказываем
		// явно и счётчик не откатываем — следующая попытка обязана упереться
		// в тот же предел.
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return id, nil
}

// scriptPair разбирает ответ скрипта — пару целых. Форма ответа Lua приходит
// нетипизированной, и молча принять от неё что угодно значило бы выдать mid из
// нулей.
func scriptPair(raw any) (first, second int64, err error) {
	pair, ok := raw.([]any)
	if !ok || len(pair) != 2 {
		return 0, 0, fmt.Errorf("скрипт вернул %T вместо пары чисел", raw)
	}
	first, ok = pair[0].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул секунду как %T", pair[0])
	}
	second, ok = pair[1].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул счётчик как %T", pair[1])
	}
	return first, second, nil
}
