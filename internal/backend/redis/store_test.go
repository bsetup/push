//go:build backends

package redis

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Контрактный набор порта Store, единый для всех драйверов (NFR-10): тот же
// прогон, что у memory и sqlite, на живом Redis. Каждый вызов фабрики получает
// собственное пространство ключей — этого требует проверка FR-32, где
// хранилище пересоздают с нуля, а инстанс Redis у всего прогона один.
func TestStoreSatisfiesPortContract(t *testing.T) {
	var seq atomic.Int64

	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		prefix := testPrefix(t) + ":" + strconv.FormatInt(seq.Add(1), 10)
		st, err := NewStore(t.Context(), StoreOptions{
			DSN:        requireDSN(t),
			KeyPrefix:  prefix,
			Now:        o.Now,
			MessageTTL: o.MessageTTL,
			ChannelTTL: o.ChannelTTL,
		})
		require.NoErrorf(t, err, "хранилище redis обязано собираться на адресе %s", dsnEnv)
		t.Cleanup(func() { dropKeys(t, prefix) })
		t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
		return st
	})
}

// ADR-0008: у индекса активного канала сборщик подрезает голову, а не ждёт,
// пока канал замолчит. Через порт этого не видно — докачка и так пропускает
// протухшее по сроку, — поэтому ссылки считаются прямо в ZSET: без подрезки
// индекс канала с многолетней перепиской рос бы без предела.
func TestCollectGarbageTrimsIndexOfActiveChannel(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	prefix := testPrefix(t)
	st, err := NewStore(t.Context(), StoreOptions{
		DSN:        requireDSN(t),
		KeyPrefix:  prefix,
		Now:        clock.Now,
		MessageTTL: time.Hour,
		ChannelTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { dropKeys(t, prefix) })
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	id, err := channel.ParseID("aa000000000000000000000000000001")
	require.NoError(t, err)
	ref := channel.Ref{Private: id}

	stale := appendMessage(t, st, "portal-a", "старое", 3600, ref)
	clock.advance(2 * time.Hour)
	fresh := appendMessage(t, st, "portal-a", "свежее", 3600, ref)

	key := st.indexKey("portal-a", indexKey{id: id})
	before, err := rawClient(t).ZRange(t.Context(), key, 0, -1).Result()
	require.NoError(t, err)
	require.Equalf(t, []string{stale.String(), fresh.String()}, before,
		"до сборки мусора в индексе обе ссылки")

	_, err = st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборщик мусора обязан отработать")

	after, err := rawClient(t).ZRange(t.Context(), key, 0, -1).Result()
	require.NoError(t, err)
	assert.Equalf(t, []string{fresh.String()}, after,
		"ссылка старше message_ttl обязана уйти из индекса живого канала, иначе индекс растёт без предела (ADR-0008)")
}

// appendMessage повторяет то, что делает публикация одного сообщения:
// фиксирует партию из одного черновика и возвращает выданный mid.
func appendMessage(
	t *testing.T, st *Store, tenant, body string, expiry uint32, rcpt ...channel.Ref,
) protocol.MessageID {
	t.Helper()
	ids, err := st.Commit(
		t.Context(),
		tenant,
		[]push.Draft{{Message: &pb.OutgoingMessage{Body: body, Expiry: expiry}, Rcpt: rcpt}},
	)
	require.NoErrorf(t, err, "запись %q обязана пройти", body)
	return ids[0]
}

// fixedClock — управляемые часы теста. Читает их и горутина драйвера, поэтому
// доступ под мьютексом: тесты гоняются с -race.
type fixedClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// Часы хранилища — часы сервера Redis, а не вызывающего инстанса (ADR-0002):
// расхождение часов между инстансами кластера порядок mid не нарушает, потому
// что секунду выдаёт та же атомарная операция, что и счётчик. Контрактный
// набор подменяет часы полем Options.Now, и без отдельной проверки боевой путь
// — тот, где поле пусто, — не исполнялся бы ни разу.
func TestCommitTakesSecondFromRedisClock(t *testing.T) {
	prefix := testPrefix(t)
	st, err := NewStore(t.Context(), StoreOptions{DSN: requireDSN(t), KeyPrefix: prefix})
	require.NoError(t, err)
	t.Cleanup(func() { dropKeys(t, prefix) })
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	before := time.Now()
	ids, err := st.Commit(t.Context(), "portal-a", []push.Draft{commitDraft("m")})
	require.NoErrorf(t, err, "партия без подменённых часов обязана проходить")
	id := ids[0]
	after := time.Now()

	assert.WithinRangef(t, id.Created(), before.Add(-2*time.Second), after.Add(2*time.Second),
		"старшие цифры %s обязаны показывать время сервера Redis, а не эпоху и не дату запуска (ADR-0002)", id)
	assert.Equalf(t, uint64(1), id.Counter(), "счётчик нового арендатора начинается с единицы: выдано %s", id)
}
