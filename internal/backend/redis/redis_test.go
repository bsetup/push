//go:build backends

// Тесты драйвера redis идут за тегом сборки backends и требуют живого Redis:
// адрес — в TEST_REDIS_DSN, отдельном пространстве имён от BSPUSH_* (это адрес
// тестового инстанса, а не переопределение конфигурации). Двойной барьер —
// тег и переменная — описан в docs/development.md §5: обычный цикл разработки
// не требует ни сети, ни живых сервисов вовсе.
package redis

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// dsnEnv — переменная с адресом тестового Redis (docs/development.md §5).
const dsnEnv = "TEST_REDIS_DSN"

// requireDSN отдаёт адрес тестового инстанса или пропускает тест: make
// test/backends гоняют и тогда, когда под рукой не все сервисы сразу.
func requireDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s не задан: тест драйвера redis требует живого инстанса", dsnEnv)
	}
	return dsn
}

// testPrefix — префикс ключей и имени канала шины, свой у каждого теста: один
// Redis обслуживает весь прогон, и соседний тест не должен видеть чужих меток.
// Оба вызова фабрики внутри одного теста получают один префикс — на этом
// держится контракт Bus, где две шины обязаны быть одного транспорта.
func testPrefix(t *testing.T) string {
	t.Helper()
	return "bspush-test:" + t.Name()
}

// rawClient — клиент теста в обход драйвера: им кладут мусор в канал шины и
// подчищают ключи после прогона.
func rawClient(t *testing.T) *goredis.Client {
	t.Helper()
	opt, err := goredis.ParseURL(requireDSN(t))
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	c := goredis.NewClient(opt)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dropKeys удаляет ключи теста. KEYS уместен там, где ключей единицы и это не
// боевой путь: в драйвере поиск по образцу не используется вовсе.
//
// Контекст здесь свой, а не t.Context(): убирают за собой на t.Cleanup, а
// контекст теста к этому моменту уже отменён.
func dropKeys(t *testing.T, prefix string) {
	t.Helper()
	ctx := context.Background()
	c := rawClient(t)
	keys, err := c.Keys(ctx, prefix+"*").Result()
	require.NoErrorf(t, err, "поиск ключей теста по префиксу %q обязан пройти", prefix)
	if len(keys) == 0 {
		return
	}
	require.NoErrorf(t, c.Del(ctx, keys...).Err(), "удаление ключей теста обязано пройти")
}

// logBuffer собирает записи лога драйвера: отказ, о котором знает только лог,
// проверяется именно им (NFR-13).
type logBuffer struct {
	mu      sync.Mutex
	records []map[string]any
}

func newLogBuffer() *logBuffer { return &logBuffer{} }

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

func (b *logBuffer) Write(p []byte) (int, error) {
	var rec map[string]any
	if err := json.Unmarshal(p, &rec); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.records = append(b.records, rec)
	return len(p), nil
}

// has отвечает, была ли запись с таким сообщением.
func (b *logBuffer) has(msg string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if rec["msg"] == msg {
			return true
		}
	}
	return false
}

// Доступность порта спрашивается у живого сервера: /readyz, отвечающий из
// драйвера, был бы зелёным и при выключенном Redis (NFR-17).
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

	// Закрытый клиент проверяется на отдельном экземпляре: закрыть тот, что
	// уберёт t.Cleanup, значит закрыть его дважды.
	closed, err := NewStore(t.Context(), StoreOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.NoErrorf(t, err, "второе хранилище обязано открываться")
	require.NoErrorf(t, closed.Close(), "драйвер закрывается")
	require.Errorf(t, closed.Ping(t.Context()), "закрытый клиент доступным считаться не может")
}
