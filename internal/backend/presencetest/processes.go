package presencetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Запись процесса переживает круг «опубликовали — прочитали» целиком: выдача
// /server-stat/ собирается из неё, и потерянное здесь поле там уже не
// восстановить (docs/compatibility.md §9.2).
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
	assert.Equalf(t, want.Limits, got[0].Limits, "запись обязана сохранить лимиты процесса")
	assert.Equalf(t, want.Daily.Messages, got[0].Daily.Messages, "запись обязана сохранить счётчики суток")
	assert.Truef(t, got[0].At.Equal(base),
		"время записи проставляет драйвер по своим часам: ожидалось %s, получено %s", base, got[0].At)
}

// Ключ записи — uid процесса: повторная публикация обновляет её, а не
// добавляет второй строкой. Иначе перезапускающийся процесс размножал бы себя
// в выдаче до истечения срока каждой копии.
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

// Процесс, переставший публиковаться, считается мёртвым и из выдачи исчезает —
// на чтении, не дожидаясь перезапуска читающего (FR-40).
func testProcessExpires(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	require.NoErrorf(t, p.PublishStats(t.Context(), processStats("host-1-84213-9f2c7a1b", 1)), "публикация обязана пройти")

	c.Advance(onlineTTL)
	require.Lenf(t, processes(t, p), 1, "через online_ttl (%s) процесс ещё жив", onlineTTL)

	c.Advance(onlineDelta + time.Second)
	assert.Emptyf(t, processes(t, p), "через online_ttl + online_delta запись мёртвого процесса обязана исчезнуть")
}

// Снятая запись процесса исчезает из выдачи сразу, чужая остаётся: штатно
// остановленный процесс иначе ещё online_ttl + online_delta числился бы живым
// в /server-stat/ остальных инстансов (П6-17). Снять запись, которой нет, —
// не отказ: процесс, чей реестр уже вычистил его как мёртвого, останавливается
// так же штатно.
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

// processStats — запись процесса в том составе, в каком её собирает шаг 12.
func processStats(uid string, channels int) push.ProcessStats {
	return push.ProcessStats{
		UID:         uid,
		PID:         84213,
		Version:     "1.2.3",
		Channels:    channels,
		Websockets:  96,
		Pollings:    32,
		ClusterMode: true,
		Limits: push.StatsLimits{
			MaxPayload:            1048576,
			MaxConnPerChannel:     100,
			MaxMessagesPerRequest: 100,
			MaxChannelsPerRequest: 100,
		},
		Daily: push.DailyStats{Messages: map[string]int64{"unknown": 4}},
	}
}
