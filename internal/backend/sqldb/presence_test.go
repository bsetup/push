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

// Контрактный набор порта Presence на диалекте SQLite (NFR-10). Живого сервиса
// он не требует, поэтому идёт в обычном make test: presence.driver = "sql" с
// путём к файлу — это рабочая конфигурация (docs/configuration.md §5), а не
// тестовая подпорка.
func TestPresenceSatisfiesPortContractOnSQLite(t *testing.T) {
	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		return newTestPresence(t, filepath.Join(t.TempDir(), "presence.db"), o)
	})
}

// У строки в SQL нет TTL, поэтому протухшие метки убирает сам драйвер. Через
// порт этого не видно — Online и так отвечает по сроку, — поэтому строки
// считаются прямо в таблице: без уборки она росла бы числом каналов,
// когда-либо бывших онлайн.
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

// Срок метки на умолчаниях драйвера — ровно 130 секунд, online_ttl +
// online_delta (FR-33): жива на 129-й секунде, мертва на 131-й. TTL у строки в
// SQL нет, и срок целиком на часах драйвера, поэтому умолчание проверяется
// здесь отдельно от контрактного набора, который передаёт сроки сам.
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
