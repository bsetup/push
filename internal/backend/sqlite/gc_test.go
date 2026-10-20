package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// gcClock — часы теста, переводимые вручную.
type gcClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *gcClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *gcClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

func gcDraft(t *testing.T, i int, expiry uint32) push.Draft {
	t.Helper()
	id, err := channel.ParseID(fmt.Sprintf("%032x", i%20+1))
	require.NoError(t, err)
	return push.Draft{Message: &pb.OutgoingMessage{Body: `{"n":1}`, Expiry: expiry}, Rcpt: []channel.Ref{{Private: id}}}
}

// Сборщик мусора не держит очередь записи весь проход: удаляет порциями, и
// между порциями очередь свободна — публикация, пришедшая посреди большой
// уборки, ждёт одну порцию, а не всю историю (шаг 23; до него проход шёл одной
// транзакцией под очередью без срока).
func TestCollectGarbageFreesWriteQueueBetweenPortions(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := &gcClock{at: t0}
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{Now: clock.Now})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
	t.Cleanup(func() { _ = st.Close() })

	const expired = 350
	drafts := make([]push.Draft, 0, expired)
	for i := range expired {
		drafts = append(drafts, gcDraft(t, i, 1))
	}
	_, err = st.Commit(t.Context(), "portal", drafts)
	require.NoErrorf(t, err, "история обязана записываться")
	clock.set(t0.Add(time.Minute))

	st.gcPortion = 100
	pauses, left := 0, -1
	st.gcPause = func() {
		pauses++
		if pauses != 1 {
			return
		}
		// Посреди уборки: очередь записи свободна, публикация проходит в
		// срок операции, а протухшее ещё не убрано целиком.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, commitErr := st.Commit(ctx, "portal", []push.Draft{gcDraft(t, 0, 3600)})
		require.NoErrorf(t, commitErr, "публикация посреди уборки обязана пройти, а не ждать конца прохода")
		require.NoError(t, st.db.QueryRowContext(t.Context(),
			`SELECT count(*) FROM messages WHERE expires_at <= ?`, clock.Now().Unix()).Scan(&left))
	}

	removed, err := st.CollectGarbage(t.Context())

	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	assert.Equalf(t, expired, removed, "удалено ровно протухшее")
	assert.Positivef(t, left, "первая пауза — посреди уборки: протухшее ещё оставалось, а публикация уже прошла")
	assert.GreaterOrEqualf(t, pauses, expired/100, "уборка шла порциями по %d: пауз %d", 100, pauses)
}

// Канал, в который написали между выборкой каналов без активности и их
// удалением, сохраняет индекс целиком: удаление перепроверяет последний mid
// канала под очередью записи. Без перепроверки свежая ссылка ушла бы вместе со
// старыми, и докачка потеряла бы только что записанное сообщение.
func TestCollectGarbageKeepsChannelRevivedBetweenSelectionAndDrop(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := &gcClock{at: t0}
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"),
		Options{Now: clock.Now, MessageTTL: 24 * time.Hour, ChannelTTL: time.Hour})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
	t.Cleanup(func() { _ = st.Close() })

	_, err = st.Commit(t.Context(), "portal", []push.Draft{gcDraft(t, 0, 86400)})
	require.NoError(t, err)
	clock.set(t0.Add(2 * time.Hour))

	revived := false
	st.gcPause = func() {
		if revived {
			return
		}
		revived = true
		_, commitErr := st.Commit(t.Context(), "portal", []push.Draft{gcDraft(t, 0, 86400)})
		require.NoErrorf(t, commitErr, "запись в канал посреди уборки обязана пройти")
	}
	_, err = st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	require.Truef(t, revived, "уборка обязана была выбрать канал без активности")

	got, err := st.Since(t.Context(), "portal", gcDraft(t, 0, 0).Rcpt, protocol.MessageID{})
	require.NoError(t, err)
	assert.Lenf(t, got, 2, "оживший канал сохраняет индекс целиком: и старую ссылку, и только что записанную")
}

// Ссылки индекса проходятся порциями и тогда, когда протухшего среди них нет:
// порция под очередью записи смотрит не больше gcPortion строк индекса, и
// хвост прохода не держит очередь на просмотре всей таблицы. На коде шага 23
// до круга исправлений 1 последняя, неполная порция удаления ссылок искала
// протухшее по всей таблице одним выражением под очередью: на миллионе ссылок
// публикация ждала её около 70 мс, на пяти миллионах — 350 мс, а отказ этой
// порции по сроку операции оставлял неубранными индексы каналов без
// активности.
func TestCollectGarbageScansIndexInPortions(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := &gcClock{at: t0}
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{Now: clock.Now})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
	t.Cleanup(func() { _ = st.Close() })

	const live = 200
	drafts := make([]push.Draft, 0, live)
	for i := range live {
		drafts = append(drafts, gcDraft(t, i, 3600))
	}
	_, err = st.Commit(t.Context(), "portal", drafts)
	require.NoErrorf(t, err, "история обязана записываться")

	st.gcPortion = 10
	pauses := 0
	st.gcPause = func() { pauses++ }
	removed, err := st.CollectGarbage(t.Context())

	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	assert.Zerof(t, removed, "живое не удаляется")
	assert.GreaterOrEqualf(t, pauses, live/10-1,
		"%d ссылок порциями по 10 строк — очередь записи свободна между порциями, а не держится на всей таблице: пауз %d",
		live, pauses)
	got, err := st.Since(t.Context(), "portal", gcDraft(t, 0, 0).Rcpt, protocol.MessageID{})
	require.NoError(t, err)
	assert.Lenf(t, got, live/20, "ссылки канала на месте: сборщик ничего живого не тронул")
}

// Ссылки старше message_ttl уходят все: окна прохода смыкаются без зазоров. Тела за этими ссылками уже удалены, и
// Since пропускает ссылку без тела, поэтому пропуск окна не виден докачке — он
// виден только растущей таблицей, и проверяется он поэтому по ней.
func TestCollectGarbageRemovesEveryStaleRef(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := &gcClock{at: t0}
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"),
		Options{Now: clock.Now, MessageTTL: time.Hour, ChannelTTL: 48 * time.Hour})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
	t.Cleanup(func() { _ = st.Close() })

	// 99 ссылок — rowid с 1 по 99, порция 7: последнее окно начинается ровно
	// на последней строке и состоит из неё одной.
	const stale = 99
	drafts := make([]push.Draft, 0, stale)
	for i := range stale {
		drafts = append(drafts, gcDraft(t, i, 60))
	}
	_, err = st.Commit(t.Context(), "portal", drafts)
	require.NoErrorf(t, err, "история обязана записываться")
	clock.set(t0.Add(2 * time.Hour))

	st.gcPortion = 7
	_, err = st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	var left int
	require.NoError(t, st.db.QueryRowContext(t.Context(), `SELECT count(*) FROM channel_index`).Scan(&left))
	assert.Zerof(t, left, "ссылок старше message_ttl обязано не остаться ни в одном окне, осталось %d из %d", left, stale)
}
