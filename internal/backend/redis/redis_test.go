//go:build backends

package redis

import (
	"context"
	"os"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const dsnEnv = "TEST_REDIS_DSN"

func requireDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s не задан: тест драйвера redis требует живого сервера Redis", dsnEnv)
	}
	return dsn
}

// Фабрики одного теста делят префикс: Bus проверяет общий транспорт.
func testPrefix(t *testing.T) string {
	t.Helper()
	return "bspush-test:" + t.Name()
}

func rawClient(t *testing.T) *goredis.Client {
	t.Helper()
	opt, err := goredis.ParseURL(requireDSN(t))
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	c := goredis.NewClient(opt)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// При t.Cleanup контекст теста уже отменён.
func dropKeys(t *testing.T, prefix string) {
	t.Helper()
	dropKeysOn(t, rawClient(t), prefix)
}

func dropKeysOn(t *testing.T, c *goredis.Client, prefix string) {
	t.Helper()
	ctx := context.Background()
	keys, err := c.Keys(ctx, prefix+"*").Result()
	require.NoErrorf(t, err, "поиск ключей теста по префиксу %q обязан пройти", prefix)
	if len(keys) == 0 {
		return
	}
	require.NoErrorf(t, c.Del(ctx, keys...).Err(), "удаление ключей теста обязано пройти")
}

// Eventually вызывает условие в своей горутине; require здесь не используют.
func anchors(ctx context.Context, c *goredis.Client, prefix, origin string) int {
	entries, err := c.XRange(ctx, busStream(prefix), "-", "+").Result()
	if err != nil {
		return -1
	}
	n := 0
	for _, e := range entries {
		if anchorOf(e.Values[fieldAnchor], origin) {
			n++
		}
	}
	return n
}

func TestDriversReportAvailabilityOfLiveServer(t *testing.T) {
	dsn := requireDSN(t)

	store, err := NewStore(t.Context(), StoreOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.NoErrorf(t, err, "хранилище обязано открываться на живом Redis")
	t.Cleanup(func() { _ = store.Close() })
	bus, err := NewBus(BusOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.NoErrorf(t, err, "шина обязана открываться на живом Redis")
	t.Cleanup(func() { require.NoErrorf(t, bus.Close(), "шина закрывается") })
	presence, err := NewPresence(PresenceOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.NoErrorf(t, err, "присутствие обязано открываться на живом Redis")
	t.Cleanup(func() {
		require.NoErrorf(t, presence.Close(), "реестр присутствия закрывается")
	})

	require.NoErrorf(t, store.Ping(t.Context()), "живой сервер обязан считаться доступным хранилищем")
	require.NoErrorf(t, bus.Ping(t.Context()), "живой сервер обязан считаться доступной шиной")
	require.NoErrorf(t, presence.Ping(t.Context()), "живой сервер обязан считаться доступным присутствием")

	closed, err := NewStore(t.Context(), StoreOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.NoErrorf(t, err, "второе хранилище обязано открываться")
	require.NoErrorf(t, closed.Close(), "драйвер закрывается")
	require.Errorf(t, closed.Ping(t.Context()), "закрытый клиент доступным считаться не может")
}
