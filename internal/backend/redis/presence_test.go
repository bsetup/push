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

func TestPresenceDefaultsToDocumentedLifetime(t *testing.T) {
	p, prefix := newTestPresence(t, PresenceOptions{})
	ref := []channel.Ref{{Private: parseID(t, "aa000000000000000000000000000001")}}

	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "метка на умолчаниях обязана быть живой, а не мгновенно протухшей")
	assert.NotEmptyf(t, prefix, "префикс ключей теста обязан быть задан")
}

func TestPresenceMarkExpiresInRedis(t *testing.T) {
	p, prefix := newTestPresence(t, PresenceOptions{OnlineTTL: 120 * time.Second, OnlineDelta: 10 * time.Second})
	id := parseID(t, "aa000000000000000000000000000001")

	require.NoErrorf(
		t,
		p.Touch(t.Context(), "portal-a", []channel.Ref{{Private: id}}),
		"отметка присутствия обязана пройти",
	)

	ttl, err := rawClient(t).TTL(t.Context(), markKey(prefix, "portal-a", privateMark, id)).Result()
	require.NoErrorf(t, err, "чтение срока ключа метки обязано пройти")
	assert.Greaterf(t, ttl, time.Duration(0), "у метки обязан быть срок жизни: без него ключи копились бы вечно")
	assert.LessOrEqualf(t, ttl, 130*time.Second, "срок метки не превышает online_ttl + online_delta (FR-33)")
}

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

// processPause переиздаёт запись до уборки в той же горутине.
func TestPresenceKeepsProcessRepublishedAfterScan(t *testing.T) {
	clock := &testClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	p, prefix := newTestPresence(t, PresenceOptions{
		OnlineTTL:   120 * time.Second,
		OnlineDelta: 10 * time.Second,
		Now:         clock.now,
	})
	const fresh, gone = "host-1-84213-9f2c7a1b", "host-2-99999-0d0e0f0a"
	require.NoErrorf(t, p.PublishStats(t.Context(), push.ProcessStats{UID: fresh, Channels: 1}),
		"публикация записи процесса обязана пройти")
	require.NoErrorf(t, p.PublishStats(t.Context(), push.ProcessStats{UID: gone, Channels: 1}),
		"публикация записи второго процесса обязана пройти")
	clock.advance(131 * time.Second)

	p.processPause = func(dead []string) {
		require.ElementsMatchf(t, dead, []string{fresh, gone},
			"в окне уборки обе записи классифицированы мёртвыми")
		require.NoErrorf(t, p.PublishStats(t.Context(), push.ProcessStats{UID: fresh, Channels: 42}),
			"перепубликация записи в окне уборки обязана пройти")
	}
	// Первый ответ — снимок до перепубликации и может быть пустым.
	_, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "чтение списка процессов в окне уборки обязано пройти")
	p.processPause = nil

	got, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "второе чтение списка процессов обязано пройти")
	require.Lenf(t, got, 1, "перепубликованная запись жива, мёртвая — вычищена")
	assert.Equalf(t, fresh, got[0].UID, "в выдаче — перепубликованная запись")
	assert.Equalf(t, 42, got[0].Channels, "запись свежая, а не протухший снимок")

	members, err := rawClient(t).SMembers(t.Context(), processIndexKey(prefix)).Result()
	require.NoErrorf(t, err, "чтение индекса процессов обязано пройти")
	assert.Equalf(t, []string{fresh}, members, "мёртвая запись ушла из индекса, свежая осталась")
	exists, err := rawClient(t).Exists(t.Context(), p.processKey(gone)).Result()
	require.NoErrorf(t, err, "проверка записи мёртвого процесса обязана пройти")
	assert.Zerof(t, exists, "мёртвая запись вычищена и из хранилища")
}

func TestPresenceRejectsMalformedDSN(t *testing.T) {
	_, err := NewPresence(PresenceOptions{DSN: "не адрес вовсе"})

	require.Errorf(t, err, "неразбираемый адрес Redis обязан давать отказ при создании драйвера")
}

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

func TestReadOnlyPresenceDoesNotForgetProcesses(t *testing.T) {
	serverClock := &testClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	server, prefix := newTestPresence(t, PresenceOptions{Now: serverClock.now})
	const uid = "host-1-84213-9f2c7a1b"
	require.NoErrorf(t, server.PublishStats(t.Context(), push.ProcessStats{UID: uid, PID: 84213}),
		"публикация записи процесса обязана пройти")

	readerClock := &testClock{at: serverClock.now().Add(time.Hour)}
	reader, err := NewPresence(
		PresenceOptions{DSN: requireDSN(t), KeyPrefix: prefix, Now: readerClock.now, ReadOnly: true},
	)
	require.NoErrorf(t, err, "присутствие на чтение обязано открываться")
	t.Cleanup(func() { _ = reader.Close() })

	got, err := reader.Processes(t.Context())

	require.NoErrorf(t, err, "чтение списка процессов обязано пройти")
	assert.Emptyf(t, got, "запись, мёртвая по часам читателя, в выдачу не попадает")
	members, err := rawClient(t).SMembers(t.Context(), processIndexKey(prefix)).Result()
	require.NoError(t, err)
	assert.Equalf(t, []string{uid}, members, "uid остаётся в индексе: чтение ничего не вычищает")
	exists, err := rawClient(t).Exists(t.Context(), reader.processKey(uid)).Result()
	require.NoError(t, err)
	assert.Equalf(t, int64(1), exists, "запись процесса остаётся: чтение ничего не удаляет")
}
