//go:build backends

package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
)

// Недоступный при старте сервер Redis старт хранилища не останавливает: оно
// собирается, отказывает на операциях и проверке готовности, а политику
// вытеснения проверяет при первой удачной связи (ADR-0035).
func TestUnreachableRedisAtStartupIsCheckedOnFirstContact(t *testing.T) {
	px := newProxy(t, requireDSN(t))
	px.Break()
	logs := newLogBuffer()

	st, err := NewStore(t.Context(), StoreOptions{
		DSN: px.dsn(), KeyPrefix: testPrefix(t), OpTimeout: 300 * time.Millisecond, Logger: logs.logger(),
	})
	require.NoErrorf(t, err, "недоступный при старте Redis не отказ")
	t.Cleanup(func() { dropKeys(t, testPrefix(t)) })
	t.Cleanup(func() { _ = st.Close() })
	assert.Truef(t, logs.hasPrefix("хранилище недоступно при старте"),
		"недоступность при старте обязана оставлять запись в логе")
	require.Errorf(t, st.Ping(t.Context()), "недоступное хранилище не готово")

	px.Repair()

	require.Eventuallyf(t, func() bool { return st.Ping(t.Context()) == nil }, 5*time.Second, 20*time.Millisecond,
		"хранилище обязано стать готовым, как только Redis ответил")
	_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
	assert.NoErrorf(t, err, "выдача mid после восстановления связи обязана проходить")
}

// Политика allkeys-* даёт отказ при старте, если сервер Redis доступен, и отказ
// порта до перезапуска, если она обнаружилась при первой связи после старта
// (ADR-0035). Нужен отдельный сервер с этой политикой (TEST_REDIS_LRU_DSN).
func TestEvictingPolicyIsRefusedAtStartupAndOnFirstContact(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_LRU_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_LRU_DSN не задан: нужен Redis с maxmemory-policy allkeys-lru")
	}

	_, err := NewStore(t.Context(), StoreOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	require.Errorf(t, err, "доступный Redis с allkeys-* обязан отвергаться при сборке хранилища")
	require.ErrorIsf(t, err, errEvictingPolicy, "отказ обязан называть политику вытеснения: %v", err)
	require.ErrorContainsf(t, err, "allkeys-", "отказ обязан называть политику: %v", err)

	px := newProxy(t, dsn)
	px.Break()
	st, err := NewStore(
		t.Context(),
		StoreOptions{DSN: px.dsn(), KeyPrefix: testPrefix(t), OpTimeout: 300 * time.Millisecond},
	)
	require.NoErrorf(t, err, "недоступный при старте Redis не отказ")
	t.Cleanup(func() { _ = st.Close() })
	px.Repair()

	var first error
	require.Eventuallyf(t, func() bool {
		first = st.Ping(t.Context())
		return first != nil && strings.Contains(first.Error(), "allkeys-")
	}, 5*time.Second, 20*time.Millisecond, "политика вытеснения обязана проверяться при первой удачной связи")
	_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
	require.ErrorIsf(t, err, errEvictingPolicy, "операции на таком Redis обязаны отказывать: %v", err)
	px.Break()
	assert.Equalf(t, first, st.Ping(t.Context()),
		"отказ политики запоминается до перезапуска, а не выясняется у Redis заново")
}

// Политика вытеснения, которую нельзя прочитать (CONFIG запрещён списком
// доступа, как у облачных Redis), работе не мешает: хранилище пишет
// предупреждение в лог, шина — запись info: вытеснение её потока и так
// оставит свою запись warn (ADR-0080, решение (г)).
func TestUnreadablePolicyIsWarnedAbout(t *testing.T) {
	dsn := requireDSN(t)
	raw := rawClient(t)
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoErrorf(t, err, "имя пользователя обязано порождаться")
	user := "bspush_noconfig_" + hex.EncodeToString(b)
	require.NoErrorf(t, raw.Do(t.Context(), "ACL", "SETUSER", user, "on", ">pw", "~*", "&*", "+@all", "-config").Err(),
		"пользователь без CONFIG обязан заводиться")
	t.Cleanup(func() { _ = raw.Do(context.Background(), "ACL", "DELUSER", user).Err() })

	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	logs := newLogBuffer()
	userDSN := "redis://" + user + ":pw@" + opt.Addr + "/" + strconv.Itoa(opt.DB)
	st, err := NewStore(t.Context(), StoreOptions{DSN: userDSN, KeyPrefix: testPrefix(t), Logger: logs.logger()})
	require.NoErrorf(t, err, "Redis без доступа к CONFIG обязан приниматься с предупреждением")
	t.Cleanup(func() { dropKeys(t, testPrefix(t)) })
	t.Cleanup(func() { _ = st.Close() })

	assert.Truef(t, logs.hasPrefix("политика вытеснения Redis не проверена"),
		"непроверенная политика обязана оставлять предупреждение в логе")
	_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
	require.NoErrorf(t, err, "хранилище с непроверенной политикой работает")

	bus, err := NewBus(BusOptions{DSN: userDSN, Origin: "host-b-1-b", KeyPrefix: testPrefix(t), Logger: logs.logger()})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = bus.Close() })
	_, err = bus.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину без доступа к CONFIG обязана открываться")
	rec := logs.record(hiddenBusPolicyRecord)
	require.NotNilf(t, rec, "непроверенная политика шины обязана оставлять запись к возврату подписки")
	assert.Equalf(t, "INFO", rec["level"], "непроверенная политика шины — info, не warn: %v", rec)
	assert.Containsf(t, rec["error"], "NOPERM", "запись несёт отказ Redis: %v", rec)
}

// hasPrefix отвечает, была ли запись, сообщение которой начинается с prefix.
func (b *logBuffer) hasPrefix(prefix string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if msg, ok := rec["msg"].(string); ok && strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}
