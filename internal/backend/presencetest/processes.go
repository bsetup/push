package presencetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

func testProcessRoundTrip(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	want := processStats("host-1-84213-9f2c7a1b", 128)

	require.NoErrorf(t, p.PublishStats(t.Context(), want), "публикация записи процесса обязана пройти")

	got := processes(t, p)
	require.Lenf(t, got, 1, "живой процесс обязан быть ровно один")
	assert.Equalf(t, want.UID, got[0].UID, "запись обязана сохранить uid процесса")
	assert.Equalf(t, want.PID, got[0].PID, "запись обязана сохранить pid")
	assert.Equalf(t, want.Channels, got[0].Channels, "запись обязана сохранить число каналов")
	assert.Equalf(t, want.Websockets, got[0].Websockets, "запись обязана сохранить число WebSocket-соединений")
	assert.Equalf(t, want.Pollings, got[0].Pollings, "запись обязана сохранить число long-poll-соединений")
	assert.Equalf(t, want.Version, got[0].Version, "запись обязана сохранить версию сборки процесса (NFR-30)")
	assert.Equalf(t, want.ClusterMode, got[0].ClusterMode, "запись обязана сохранить признак кластера")
	assert.Truef(t, got[0].At.Equal(base),
		"время записи проставляет драйвер по своим часам: ожидалось %s, получено %s", base, got[0].At)
}

func testProcessReplacedByUID(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	first := processStats("host-1-84213-9f2c7a1b", 1)
	second := processStats("host-1-84213-9f2c7a1b", 42)
	other := processStats("host-2-11111-0badc0de", 7)

	require.NoErrorf(t, p.PublishStats(t.Context(), first), "первая публикация обязана пройти")
	require.NoErrorf(t, p.PublishStats(t.Context(), other), "публикация второго процесса обязана пройти")
	c.Advance(time.Minute)
	require.NoErrorf(t, p.PublishStats(t.Context(), second), "повторная публикация обязана пройти")

	got := processes(t, p)
	require.Lenf(t, got, 2, "процессов двое: повторная публикация обновляет запись, а не добавляет новую")
	byUID := map[string]push.ProcessStats{}
	for _, s := range got {
		byUID[s.UID] = s
	}
	assert.Equalf(t, second.Channels, byUID[second.UID].Channels, "запись обязана нести значения последней публикации")
	assert.Equalf(t, other.Channels, byUID[other.UID].Channels, "чужая запись обязана остаться нетронутой")
}

func testProcessExpires(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	require.NoErrorf(t, p.PublishStats(t.Context(), processStats("host-1-84213-9f2c7a1b", 1)), "публикация обязана пройти")

	c.Advance(onlineTTL)
	require.Lenf(t, processes(t, p), 1, "через online_ttl (%s) процесс ещё жив", onlineTTL)

	c.Advance(onlineDelta + time.Second)
	assert.Emptyf(t, processes(t, p), "через online_ttl + online_delta запись мёртвого процесса обязана исчезнуть")
}

func testProcessRemoved(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	gone := processStats("host-1-84213-9f2c7a1b", 1)
	other := processStats("host-2-11111-0badc0de", 7)
	require.NoErrorf(t, p.PublishStats(t.Context(), gone), "публикация обязана пройти")
	require.NoErrorf(t, p.PublishStats(t.Context(), other), "публикация второго процесса обязана пройти")

	require.NoErrorf(t, p.RemoveStats(t.Context(), gone.UID), "снятие записи обязано пройти")

	got := processes(t, p)
	require.Lenf(t, got, 1, "в выдаче остаётся только чужая запись, получено %v", got)
	assert.Equalf(t, other.UID, got[0].UID, "снимается только названная запись")
	assert.NoErrorf(t, p.RemoveStats(t.Context(), gone.UID), "снятие уже снятой записи — не отказ")
}

func processes(t *testing.T, p push.Presence) []push.ProcessStats {
	t.Helper()
	got, err := p.Processes(t.Context())
	require.NoErrorf(t, err, "чтение списка процессов обязано пройти без ошибки")
	return got
}

func processStats(uid string, channels int) push.ProcessStats {
	return push.ProcessStats{
		UID:         uid,
		PID:         84213,
		Version:     "1.2.3",
		Channels:    channels,
		Websockets:  96,
		Pollings:    32,
		ClusterMode: true,
	}
}
