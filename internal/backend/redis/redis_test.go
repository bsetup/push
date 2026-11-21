//go:build backends

// Тесты драйвера redis идут за тегом сборки backends и требуют живого сервера
// Redis: адрес — в TEST_REDIS_DSN, отдельном от BSPUSH_* (это адрес тестового
// сервера, а не переопределение конфигурации). Тег и переменная вместе держат
// обычный цикл разработки без сети и живых сервисов (docs/development.md §5).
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

// requireDSN отдаёт адрес тестового сервера или пропускает тест: make
// test/backends гоняют и тогда, когда под рукой не все сервисы сразу.
func requireDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s не задан: тест драйвера redis требует живого сервера Redis", dsnEnv)
	}
	return dsn
}

// testPrefix — префикс ключей и потока шины, свой у каждого теста: один
// Redis обслуживает весь прогон, и соседний тест не должен видеть чужих меток.
// Оба вызова фабрики внутри одного теста получают один префикс — на этом
// держится контракт Bus, где две шины обязаны быть одного транспорта.
func testPrefix(t *testing.T) string {
	t.Helper()
	return "bspush-test:" + t.Name()
}

// rawClient — клиент теста в обход драйвера: им кладут мусор в поток шины,
// смотрят его записи и подчищают ключи после прогона.
func rawClient(t *testing.T) *goredis.Client {
	t.Helper()
	opt, err := goredis.ParseURL(requireDSN(t))
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	c := goredis.NewClient(opt)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dropKeys удаляет ключи теста. KEYS уместен там, где ключей единицы и это не
// боевой путь: драйвер поиск по образцу не использует.
//
// Контекст здесь context.Background(): на t.Cleanup контекст теста уже
// отменён.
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
// проверяется по нему (NFR-13).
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
func (b *logBuffer) has(msg string) bool { return b.count(msg) > 0 }

// record — первая запись с таким сообщением; nil — такой не было.
func (b *logBuffer) record(msg string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

// count — сколько было записей с таким сообщением.
func (b *logBuffer) count(msg string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, rec := range b.records {
		if rec["msg"] == msg {
			n++
		}
	}
	return n
}

// anchors — сколько якорей процесса origin сейчас в потоке шины теста; -1 —
// поток не прочитан. Без require: зовётся из условий require.Eventually, а те
// идут в своей горутине.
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

// Ping драйверов спрашивает сервер Redis: ответ без спроса был бы зелёным и
// при выключенном сервере (NFR-17). Живой сервер даёт доступные порты, а
// закрытый клиент — ошибку.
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
