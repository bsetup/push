package sqldb

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Драйвер проходит общий контрактный набор порта Presence (NFR-10) на диалекте
// SQLite. Живой сервис не нужен, поэтому тест идёт в обычном make test:
// presence.driver = "sql" с путём к файлу — рабочая конфигурация
// (site/content/docs/configuration/params.md).
func TestPresenceSatisfiesPortContractOnSQLite(t *testing.T) {
	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		return newTestPresence(t, filepath.Join(t.TempDir(), "presence.db"), o)
	})
}

// У строки в SQL нет TTL, поэтому протухшие метки убирает сам драйвер (см.
// Presence). Через порт это не видно, Online и так отвечает по сроку, поэтому
// строки считаются прямо в таблице: без уборки она росла бы с каждым когда-либо
// бывшим онлайн каналом.
func TestTouchSweepsExpiredMarks(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	p := newTestPresence(t, filepath.Join(t.TempDir(), "presence.db"), presencetest.Options{
		Now:         clock.Now,
		OnlineTTL:   100 * time.Second,
		OnlineDelta: 30 * time.Second,
	})

	require.NoError(t, p.Touch(t.Context(), "portal-a", []channel.Ref{
		{Private: mustChannelID(t, "aa000000000000000000000000000001")}}))
	require.Equalf(t, 1, countMarks(t, p), "первая отметка обязана остаться в таблице")

	clock.advance(200 * time.Second)
	require.NoError(t, p.Touch(t.Context(), "portal-a", []channel.Ref{
		{Private: mustChannelID(t, "bb000000000000000000000000000002")}}))

	assert.Equalf(t, 1, countMarks(t, p),
		"метка, протухшая больше чем на online_ttl + online_delta, обязана уйти из таблицы: TTL строки в SQL нет")
}

// Срок метки на умолчаниях драйвера — online_ttl + online_delta (FR-33): жива
// на 129-й секунде, мертва на 131-й. TTL у строки в SQL нет, срок целиком на
// часах драйвера, поэтому умолчание проверяется отдельно от контрактного
// набора, который передаёт сроки сам.
func TestPresenceDefaultLifetimeIsHundredThirtySeconds(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	p := newTestPresence(t, filepath.Join(t.TempDir(), "presence.db"), presencetest.Options{Now: clock.Now})
	ref := []channel.Ref{{Private: mustChannelID(t, "aa000000000000000000000000000001")}}
	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	clock.advance(129 * time.Second)
	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "на 129-й секунде метка на умолчаниях ещё жива")

	clock.advance(2 * time.Second)
	got, err = p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{false}, got, "на 131-й секунде метка на умолчаниях протухла: срок — 120 + 10 секунд")
}

// Вычистка мёртвых записей (FR-40) не трогает запись, переизданную после
// выборки: между чтением реестра и удалением процесс может опубликовать
// свежие stats по тому же uid. Сценарий детерминирован швом processPause —
// переиздание происходит до удаления, на той же горутине, без снов и гонок.
func TestProcessCleanupKeepsRecordRepublishedAfterScan(t *testing.T) {
	base := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	clock := &fixedClock{at: base}
	p := newTestPresence(t, filepath.Join(t.TempDir(), "presence.db"), presencetest.Options{
		Now:         clock.Now,
		OnlineTTL:   100 * time.Second,
		OnlineDelta: 30 * time.Second,
	})
	assertProcessCleanupKeepsRepublished(t, p, base, clock)
}

// assertProcessCleanupKeepsRepublished — сценарий гонки уборки (FR-40) на уже
// открытом реестре: тот же на файле SQLite и на живых MySQL/PostgreSQL
// (присутствие переиздаётся в окне между выборкой и удалением).
func assertProcessCleanupKeepsRepublished(t *testing.T, p *Presence, base time.Time, clock *fixedClock) {
	t.Helper()

	// Два живых процесса: один переиздастся в окне уборки, второй замолчит.
	require.NoError(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "live-a", Channels: 1}))
	require.NoError(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "gone-b", Channels: 1}))

	// Оба протухли по часам: Processes отнесёт обе записи к мёртвым.
	clock.advance(131 * time.Second)

	p.processPause = func(dead []string) {
		require.Lenf(t, dead, 2, "вычистке адресованы обе записи, протухшие на срок жизни")
		require.NoErrorf(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "live-a", Channels: 42}),
			"переиздание записи между выборкой и удалением обязано пройти")
	}

	// Первый ответ — снимок до переиздания: пустым он быть вправе.
	_, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "чтение реестра процессов обязано пройти")

	p.processPause = nil
	second, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "повторное чтение реестра процессов обязано пройти")

	assert.Equalf(t, []push.ProcessStats{{
		UID:      "live-a",
		At:       base.Add(131 * time.Second),
		Channels: 42,
	}}, second, "переизданная запись обязана остаться живой с новыми счётчиками, а замолчавший сосед — уйти")

	// Физическое удаление: замолчавшей записи нет и в таблице, а не только в
	// отфильтрованной выдаче — фильтр молчал бы и при выключенной уборке.
	assert.Zerof(t, countProcessRows(t, p, "gone-b"),
		"мёртвая запись обязана уйти из presence_processes физически: без уборки таблица росла бы")
	assert.Equalf(t, 1, countProcessRows(t, p, "live-a"),
		"переизданная запись обязана остаться в presence_processes")
}

// countProcessRows — число строк записи процесса прямо в таблице: выдача
// Processes фильтрует мёртвых, и её пустота не доказывает удаления.
func countProcessRows(t *testing.T, p *Presence, uid string) int {
	t.Helper()

	var n int
	require.NoError(t, p.db.QueryRowContext(
		t.Context(), p.d.bind(`SELECT count(*) FROM presence_processes WHERE uid = ?`), uid).Scan(&n))
	return n
}

func countMarks(t *testing.T, p *Presence) int {
	t.Helper()

	var n int
	require.NoError(t, p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM presence_marks`).Scan(&n))
	return n
}

func mustChannelID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return id
}

// fixedClock — управляемые часы теста. Читают их и горутины драйвера, поэтому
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

func newTestPresence(t *testing.T, dsn string, o presencetest.Options) *Presence {
	t.Helper()

	p, err := NewPresence(t.Context(), PresenceOptions{
		DSN:         dsn,
		Now:         o.Now,
		OnlineTTL:   o.OnlineTTL,
		OnlineDelta: o.OnlineDelta,
	})
	require.NoErrorf(t, err, "реестр присутствия обязан открываться на %s", Dialect(dsn))
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}
