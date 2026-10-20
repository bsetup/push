// Package presencetest — контрактный набор тестов порта Presence, единый для
// всех драйверов (NFR-10). Драйвер объявляет у себя один тест, вызывающий Run
// со своей фабрикой, и добавляет рядом только то, что специфично именно для
// него.
//
// Пакет не может называться presencetest_test: его импортируют тесты других
// пакетов, а _test-пакеты за свои пределы не экспортируются — тот же приём,
// что у net/http/httptest и у storetest.
package presencetest

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Options — то, чем контракт управляет в драйвере: часы и две составляющие
// срока жизни метки. Часы обязаны быть подменяемыми — иначе протухание метки
// проверялось бы двухминутным ожиданием.
type Options struct {
	Now         func() time.Time
	OnlineTTL   time.Duration
	OnlineDelta time.Duration
}

// Factory открывает пустой реестр присутствия на заданных настройках и сама
// регистрирует освобождение ресурсов через t.Cleanup.
type Factory func(t *testing.T, o Options) push.Presence

// base — точка отсчёта управляемых часов.
var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

const (
	// Идентификаторы каналов контракта: настоящие порождаются как md5,
	// контракту важна только различимость.
	chanA   = "aa000000000000000000000000000001"
	chanB   = "bb000000000000000000000000000002"
	chanPub = "cc000000000000000000000000000003"
	tenantA = "portal-a"
	tenantB = "portal-b"

	// Умолчания FR-33: метка живёт online_ttl + online_delta = 130 секунд.
	onlineTTL   = 120 * time.Second
	onlineDelta = 10 * time.Second
)

// Run прогоняет контракт порта Presence поверх фабрики драйвера (NFR-10).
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

// clock — управляемые часы драйвера. Читают их горутины драйвера, поэтому
// доступ под мьютексом: контрактный набор гоняется с -race.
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

// options собирает настройки по умолчанию (FR-33).
func (c *clock) options() Options {
	return Options{Now: c.Now, OnlineTTL: onlineTTL, OnlineDelta: onlineDelta}
}

// online — короткая форма запроса присутствия по одному каналу.
func online(t *testing.T, p push.Presence, tenant string, rcpt ...channel.Ref) []bool {
	t.Helper()
	got, err := p.Online(t.Context(), tenant, rcpt)
	require.NoErrorf(t, err, "Online(%q) обязан отвечать без ошибки", tenant)
	require.Lenf(t, got, len(rcpt), "Online обязан ответить по каждому запрошенному каналу")
	return got
}

// touch — короткая форма отметки присутствия.
func touch(t *testing.T, p push.Presence, tenant string, rcpt ...channel.Ref) {
	t.Helper()
	require.NoErrorf(t, p.Touch(t.Context(), tenant, rcpt), "Touch(%q) обязан пройти", tenant)
}

// privateRef — канал без публичной части.
func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

// publicRef — канал, названный публичным идентификатором: приватной части у
// такого адреса нет (ChannelId.isPrivate = false оригинала).
func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

// pairRef — канал подписки с публичным псевдонимом: две части одной метки.
func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}
