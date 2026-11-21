//go:build backends

package redis

import (
	"context"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Политика allkeys-* у Redis шины — предупреждение при подписке, а не отказ
// (ADR-0080, решение (г)): вытесненный поток ловит проверка непрерывности, и
// шина работает. Запись одна, сколько бы якорей тишины ни поставила подписка
// и сколько бы соединений ни открыла шина: пишется только новый ответ Redis
// (ADR-0081). Нужен отдельный сервер с этой политикой (TEST_REDIS_LRU_DSN).
func TestBusWarnsAboutEvictingPolicyOnceAndWorks(t *testing.T) {
	dsn := requireLRUDSN(t)
	prefix := testPrefix(t)
	raw := lruClient(t, dsn, prefix)
	logs := newLogBuffer()

	recv, err := NewBus(BusOptions{
		DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix, ReadIdle: 20 * time.Millisecond, Logger: logs.logger(),
	})
	require.NoErrorf(t, err, "Redis с allkeys-* шине не отказ")
	t.Cleanup(func() { _ = recv.Close() })
	stream, err := recv.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на Redis с allkeys-* обязана открываться")

	rec := logs.record(evictingBusPolicyRecord)
	require.NotNilf(t, rec, "политика allkeys-* обязана оставлять запись к возврату подписки")
	assert.Equalf(t, "WARN", rec["level"], "allkeys-* у шины — предупреждение: %v", rec)
	assert.Equalf(t, "allkeys-lru", rec["policy"], "запись называет политику: %v", rec)

	sender := newSender(t, dsn, prefix, "host-a-1-a")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("на allkeys-lru")), "публикация на шину обязана пройти")
	env := awaitEnvelope(t, stream, "конверт через Redis с allkeys-lru")
	assert.Equalf(t, "на allkeys-lru", env.Message.GetBody(), "шина на allkeys-* доставляет: %+v", env)

	require.Eventuallyf(t, func() bool { return anchors(t.Context(), raw, prefix, "host-b-1-b") > 3 },
		5*time.Second, 10*time.Millisecond, "по сроку тишины процесс обязан ставить якоря")
	assert.Equalf(t, 1, logs.count(evictingBusPolicyRecord),
		"предупреждение — одно на ответ Redis, а не на каждый якорь и соединение")
}

// Redis шины, недоступный при подписке, спрашивается о политике при первой
// удачной связи, как хранилище (ADR-0035).
func TestBusChecksEvictingPolicyOnFirstContact(t *testing.T) {
	dsn := requireLRUDSN(t)
	prefix := testPrefix(t)
	lruClient(t, dsn, prefix)
	px := newProxy(t, dsn)
	px.Break()
	logs := newLogBuffer()

	b := newBreakableBus(t, px, prefix, BusOptions{Logger: logs.logger()})
	_, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "недоступный Redis не отменяет подписку")
	assert.Falsef(t, logs.has(evictingBusPolicyRecord), "без связи политику не спросить")

	px.Repair()

	require.Eventuallyf(t, func() bool { return logs.has(evictingBusPolicyRecord) }, 5*time.Second,
		10*time.Millisecond, "политика обязана проверяться при первой удачной связи после подписки")
}

// Политика, которая ключей без срока не вытесняет, записи не оставляет:
// предупреждать не о чем. Общий тестовый Redis — с noeviction по умолчанию.
func TestBusIsQuietAboutNoeviction(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	policy, err := rawClient(t).ConfigGet(t.Context(), "maxmemory-policy").Result()
	require.NoErrorf(t, err, "политика общего Redis обязана читаться")
	require.Equalf(t, "noeviction", policy["maxmemory-policy"], "тест ждёт общий Redis с политикой по умолчанию")
	logs := newLogBuffer()

	b, err := NewBus(BusOptions{DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix, Logger: logs.logger()})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	_, err = b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	seen, known := b.policy.answer()
	assert.Truef(t, known && seen == "noeviction", "политика спрошена к возврату подписки: %q", seen)
	assert.Falsef(t, logs.has(evictingBusPolicyRecord), "noeviction потока не вытесняет: предупреждать не о чем")
	assert.Falsef(t, logs.has(hiddenBusPolicyRecord), "политика прочитана: записи о непроверенной нет")
}

// requireLRUDSN отдаёт адрес отдельного Redis с maxmemory-policy allkeys-lru
// или пропускает тест: политику общего сервера не переключить, с ним
// одновременно работают соседние пакеты.
func requireLRUDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_REDIS_LRU_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_LRU_DSN не задан: нужен Redis с maxmemory-policy allkeys-lru")
	}
	return dsn
}

// lruClient — клиент Redis с allkeys-lru в обход драйвера. Поток шины теста
// он удаляет после прогона: dropKeys чистит только общий сервер. Контекст —
// context.Background(): на t.Cleanup контекст теста уже отменён.
func lruClient(t *testing.T, dsn, prefix string) *goredis.Client {
	t.Helper()
	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес TEST_REDIS_LRU_DSN обязан разбираться")
	c := goredis.NewClient(opt)
	t.Cleanup(func() {
		_ = c.Del(context.Background(), busStream(prefix)).Err()
		_ = c.Close()
	})
	return c
}
