//go:build backends

package redis

import (
	"sync"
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
	dsn := requireDSN(t)

	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		prefix := testPrefix(t)
		p, err := NewPresence(PresenceOptions{
			DSN:         dsn,
			KeyPrefix:   prefix,
			OnlineTTL:   o.OnlineTTL,
			OnlineDelta: o.OnlineDelta,
			Now:         o.Now,
		})
		require.NoErrorf(t, err, "реестр присутствия обязан открываться")
		t.Cleanup(func() {
			dropKeys(t, prefix)
			_ = p.Close()
		})
		return p
	})
}

// Умолчания драйвера — умолчания FR-33: пустые опции обязаны давать 120 + 10
// секунд, а не «ноль», который протухал бы метку в тот же миг.
func TestPresenceDefaultsToDocumentedLifetime(t *testing.T) {
	p, prefix := newTestPresence(t, PresenceOptions{})
	ref := []channel.Ref{{Private: parseID(t, "aa000000000000000000000000000001")}}

	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "метка на умолчаниях обязана быть живой, а не мгновенно протухшей")
	assert.NotEmptyf(t, prefix, "префикс ключей теста обязан быть задан")
}

// У метки в Redis обязан быть свой срок: процесс, ушедший без снятия меток,
// иначе оставлял бы их в общем хранилище навсегда. Часы драйвера решают, жива
// ли метка, а TTL — уборщик за ними.
func TestPresenceMarkExpiresInRedis(t *testing.T) {
	p, prefix := newTestPresence(t, PresenceOptions{OnlineTTL: 120 * time.Second, OnlineDelta: 10 * time.Second})
	id := parseID(t, "aa000000000000000000000000000001")

	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", []channel.Ref{{Private: id}}), "отметка присутствия обязана пройти")

	ttl, err := rawClient(t).TTL(t.Context(), markKey(prefix, "portal-a", privateMark, id)).Result()
	require.NoErrorf(t, err, "чтение срока ключа метки обязано пройти")
	assert.Greaterf(t, ttl, time.Duration(0), "у метки обязан быть срок жизни: без него ключи копились бы вечно")
	assert.LessOrEqualf(t, ttl, 130*time.Second, "срок метки не превышает online_ttl + online_delta (FR-33)")
}

// Мёртвая запись процесса вычищается не только из выдачи, но и из индекса:
// иначе список uid'ов рос бы на каждом перезапуске процесса до бесконечности.
func TestPresenceRemovesDeadProcessFromIndex(t *testing.T) {
	clock := &testClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	p, prefix := newTestPresence(t, PresenceOptions{
		OnlineTTL:   120 * time.Second,
		OnlineDelta: 10 * time.Second,
		Now:         clock.now,
	})

	require.NoErrorf(t, p.PublishStats(t.Context(), push.ProcessStats{UID: "host-1-84213-9f2c7a1b", PID: 84213}),
		"публикация записи процесса обязана пройти")
	clock.advance(131 * time.Second)

	got, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "чтение списка процессов обязано пройти")
	require.Emptyf(t, got, "мёртвая запись обязана исчезнуть из выдачи (FR-40)")

	members, err := rawClient(t).SMembers(t.Context(), processIndexKey(prefix)).Result()
	require.NoErrorf(t, err, "чтение индекса процессов обязано пройти")
	assert.Emptyf(t, members, "мёртвая запись обязана исчезнуть и из индекса, а не только из выдачи")
}

// Неразбираемый адрес — отказ при создании драйвера, а не при первой отметке.
func TestPresenceRejectsMalformedDSN(t *testing.T) {
	_, err := NewPresence(PresenceOptions{DSN: "не адрес вовсе"})

	require.Errorf(t, err, "неразбираемый адрес Redis обязан давать отказ при создании драйвера")
}

// newTestPresence открывает драйвер на префиксе теста и убирает за собой.
func newTestPresence(t *testing.T, o PresenceOptions) (*Presence, string) {
	t.Helper()
	o.DSN = requireDSN(t)
	o.KeyPrefix = testPrefix(t)
	p, err := NewPresence(o)
	require.NoErrorf(t, err, "реестр присутствия обязан открываться")
	t.Cleanup(func() {
		dropKeys(t, o.KeyPrefix)
		_ = p.Close()
	})
	return p, o.KeyPrefix
}

// testClock — управляемые часы драйвера: протухание иначе проверялось бы
// двухминутным ожиданием.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}
