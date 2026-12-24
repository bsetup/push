package presencetest

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

type Options struct {
	Now         func() time.Time
	OnlineTTL   time.Duration
	OnlineDelta time.Duration
}

// Factory открывает пустой драйвер и регистрирует освобождение
// ресурсов через t.Cleanup.
type Factory func(t *testing.T, o Options) push.Presence

var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

const (
	chanA   = "aa000000000000000000000000000001"
	chanB   = "bb000000000000000000000000000002"
	chanPub = "cc000000000000000000000000000003"
	tenantA = "portal-a"
	tenantB = "portal-b"

	onlineTTL   = 120 * time.Second
	onlineDelta = 10 * time.Second
)

func Run(t *testing.T, newPresence Factory) {
	t.Helper()

	t.Run("Touch помечает все каналы соединения", func(t *testing.T) { testTouchEveryChannel(t, newPresence) })
	t.Run("Touch помечает обе части канала", func(t *testing.T) { testTouchBothParts(t, newPresence) })
	t.Run("Touch элементов с общей частью", func(t *testing.T) { testTouchOverlappingElements(t, newPresence) })
	t.Run("метка живёт online_ttl + online_delta", func(t *testing.T) { testMarkLifetime(t, newPresence) })
	t.Run("повторный Touch продлевает метку", func(t *testing.T) { testTouchRenews(t, newPresence) })
	t.Run("Online сохраняет порядок запроса", func(t *testing.T) { testOnlineKeepsOrder(t, newPresence) })
	t.Run("Online не видит меток чужого арендатора", func(t *testing.T) { testTenantIsolation(t, newPresence) })
	t.Run("Online на пустом списке не ошибка", func(t *testing.T) { testOnlineWithoutChannels(t, newPresence) })
	t.Run("список наибольшей допустимой длины — одним вызовом", func(t *testing.T) { testListAtCeiling(t, newPresence) })

	t.Run("запись процесса переживает круг", func(t *testing.T) { testProcessRoundTrip(t, newPresence) })
	t.Run("запись процесса обновляется по uid", func(t *testing.T) { testProcessReplacedByUID(t, newPresence) })
	t.Run("мёртвая запись процесса вычищается", func(t *testing.T) { testProcessExpires(t, newPresence) })
	t.Run("снятая запись процесса исчезает сразу", func(t *testing.T) { testProcessRemoved(t, newPresence) })
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func newClock() *clock { return &clock{at: base} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func (c *clock) options() Options {
	return Options{Now: c.Now, OnlineTTL: onlineTTL, OnlineDelta: onlineDelta}
}

func online(t *testing.T, p push.Presence, tenant string, rcpt ...channel.Ref) []bool {
	t.Helper()
	got, err := p.Online(t.Context(), tenant, rcpt)
	require.NoErrorf(t, err, "Online(%q) обязан отвечать без ошибки", tenant)
	require.Lenf(t, got, len(rcpt), "Online обязан ответить по каждому запрошенному каналу")
	return got
}

func touch(t *testing.T, p push.Presence, tenant string, rcpt ...channel.Ref) {
	t.Helper()
	require.NoErrorf(t, p.Touch(t.Context(), tenant, rcpt), "Touch(%q) обязан пройти", tenant)
}

func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}
