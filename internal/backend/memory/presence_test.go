package memory

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Контрактный набор порта Presence, единый для всех драйверов (NFR-10):
// драйвер не переписывает проверки, а подставляет фабрику.
func TestPresenceSatisfiesPortContract(t *testing.T) {
	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		p := NewPresence(PresenceOptions{Now: o.Now, OnlineTTL: o.OnlineTTL, OnlineDelta: o.OnlineDelta})
		t.Cleanup(func() { _ = p.Close() })
		return p
	})
}

// Умолчания драйвера — умолчания FR-33: пустые опции обязаны давать 120 + 10
// секунд, а не «ноль», который протухал бы метку в тот же миг.
func TestPresenceDefaultsToDocumentedLifetime(t *testing.T) {
	p := NewPresence(PresenceOptions{})
	t.Cleanup(func() { _ = p.Close() })

	id, err := channel.ParseID("aa000000000000000000000000000001")
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")
	ref := []channel.Ref{{Private: id}}

	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "метка на умолчаниях обязана быть живой, а не мгновенно протухшей")
}

// Срок метки на умолчаниях — ровно 130 секунд, online_ttl + online_delta
// (FR-33): жива на 129-й секунде, мертва на 131-й. Контрактный набор проверяет
// то же на значениях, которые передаёт сам; здесь — что их сумма и есть
// умолчание драйвера.
func TestPresenceDefaultLifetimeIsHundredThirtySeconds(t *testing.T) {
	at := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	p := NewPresence(PresenceOptions{Now: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}})
	t.Cleanup(func() { _ = p.Close() })
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(d)
	}
	id, err := channel.ParseID("aa000000000000000000000000000001")
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")
	ref := []channel.Ref{{Private: id}}
	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	advance(129 * time.Second)
	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "на 129-й секунде метка на умолчаниях ещё жива")

	advance(2 * time.Second)
	got, err = p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{false}, got, "на 131-й секунде метка на умолчаниях протухла: срок — 120 + 10 секунд")
}

// manualClock — часы, которые двигает только тест.
type manualClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *manualClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func privateRef(t *testing.T, n int) []channel.Ref {
	t.Helper()
	id, err := channel.ParseID(fmt.Sprintf("%032x", n+1))
	require.NoErrorf(t, err, "идентификатор канала %d обязан разбираться", n)
	return []channel.Ref{{Private: id}}
}

// Метки с вышедшим сроком вычищаются: ставит их только Touch, а читатель
// протухшую просто не считает живой, и без вычистки карта росла бы на каждый
// канал, когда-либо виденный процессом, до его перезапуска — каналы клиентов
// Bitrix сменяются, а присутствие в памяти стоит в пресете standalone (СК-341).
// Размер карты наружу не виден, поэтому тест читает её напрямую: другого пути
// отличить вычищенную метку от протухшей нет.
func TestPresenceSweepsExpiredMarks(t *testing.T) {
	clock := &manualClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	p := NewPresence(PresenceOptions{Now: clock.now})
	t.Cleanup(func() { _ = p.Close() })
	size := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.marks)
	}
	const crowd = 1000
	for n := range crowd {
		require.NoErrorf(t, p.Touch(t.Context(), "portal-a", privateRef(t, n)), "отметка присутствия обязана пройти")
	}
	require.Equalf(t, crowd, size(), "до срока все метки лежат в карте")

	// Канал, отмеченный посреди срока, переживает вычистку, наступившую после
	// протухания первых меток, и остаётся онлайн.
	clock.advance(100 * time.Second)
	living := privateRef(t, crowd)
	require.NoError(t, p.Touch(t.Context(), "portal-a", living))
	clock.advance(40 * time.Second)
	require.NoError(t, p.Touch(t.Context(), "portal-a", privateRef(t, crowd+1)))

	assert.Equalf(t, 2, size(), "после срока в карте остаются только метки, чей срок не вышел")
	online, err := p.Online(t.Context(), "portal-a", living)
	require.NoError(t, err)
	assert.Equalf(t, []bool{true}, online, "вычистка не трогает живую метку")
	gone, err := p.Online(t.Context(), "portal-a", privateRef(t, 0))
	require.NoError(t, err)
	assert.Equalf(t, []bool{false}, gone, "вычищенная метка — не в сети")
}

// Запись процесса переходит в драйвер и выходит из него копией карт счётчиков:
// драйвер в памяти не сериализует запись, как Redis и SQL, и без копии
// вызывающий и все читатели делили бы одни и те же карты (СК-342).
func TestPresenceDoesNotShareDailyMapsWithCallersOrReaders(t *testing.T) {
	p := NewPresence(PresenceOptions{})
	t.Cleanup(func() { _ = p.Close() })
	daily := push.DailyStats{
		Requests: map[string]int64{"pull": 1},
		Messages: map[string]int64{"im": 1},
	}
	require.NoError(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "host-1-1-aaaa", Daily: daily}))

	daily.Requests["pull"] = 99
	first, err := p.Processes(t.Context())
	require.NoError(t, err)
	require.Len(t, first, 1)
	assert.Equalf(t, int64(1), first[0].Daily.Requests["pull"],
		"карта публикующего, изменённая после PublishStats, не меняет запись процесса")

	first[0].Daily.Requests["pull"] = 77
	first[0].Daily.Messages["im"] = 77
	second, err := p.Processes(t.Context())
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Equalf(t, int64(1), second[0].Daily.Requests["pull"], "карта читателя не меняет запись процесса: счётчик запросов")
	assert.Equalf(t, int64(1), second[0].Daily.Messages["im"], "карта читателя не меняет запись процесса: счётчик сообщений")
}

// slog.Handler, проверяющий в каждой записи, свободна ли блокировка
// присутствия: запись под блокировкой держала бы Touch и Online на время
// вывода журнала — чужого кода (CON-08, СК-343).
type lockProbe struct {
	probe func() bool // true — блокировка свободна
	held  atomic.Int64
	seen  atomic.Int64
}

func (h *lockProbe) Enabled(context.Context, slog.Level) bool { return true }
func (h *lockProbe) Handle(context.Context, slog.Record) error {
	h.seen.Add(1)
	if !h.probe() {
		h.held.Add(1)
	}
	return nil
}
func (h *lockProbe) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *lockProbe) WithGroup(string) slog.Handler      { return h }

func TestPresenceLogsDeadProcessOutsideLock(t *testing.T) {
	clock := &manualClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	h := &lockProbe{}
	p := NewPresence(PresenceOptions{Now: clock.now, Logger: slog.New(h)})
	t.Cleanup(func() { _ = p.Close() })
	h.probe = func() bool {
		if !p.mu.TryLock() {
			return false
		}
		p.mu.Unlock()
		return true
	}
	require.NoError(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "host-1-1-aaaa"}))
	clock.advance(time.Hour)

	live, err := p.Processes(t.Context())

	require.NoError(t, err)
	assert.Emptyf(t, live, "процесс, не публиковавшийся дольше срока, мёртв")
	require.Equalf(t, int64(1), h.seen.Load(), "вычистка мёртвого процесса обязана попасть в журнал")
	assert.Zerof(t, h.held.Load(), "запись о вычистке идёт после снятия блокировки присутствия")
}
