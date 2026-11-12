package stats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/push"
)

// fakePresence — реестр процессов, каким его видит статистика: то, что ей
// отдали, она и публикует, а что лежит в реестре — то и читает.
type fakePresence struct {
	published []push.ProcessStats
	living    []push.ProcessStats
	removed   []string
	publishErr,
	readErr,
	removeErr error
}

func (p *fakePresence) RemoveStats(_ context.Context, uid string) error {
	if p.removeErr != nil {
		return p.removeErr
	}
	p.removed = append(p.removed, uid)
	return nil
}

func (p *fakePresence) PublishStats(_ context.Context, s push.ProcessStats) error {
	if p.publishErr != nil {
		return p.publishErr
	}
	// Время записи проставляет драйвер — им же он потом судит о её смерти.
	s.At = time.UnixMilli(1785961400123)
	p.published = append(p.published, s)
	return nil
}

func (p *fakePresence) Processes(_ context.Context) ([]push.ProcessStats, error) {
	if p.readErr != nil {
		return nil, p.readErr
	}
	return p.living, nil
}

func testProcess(t *testing.T, pr Presence, tune ...func(*ProcessOptions)) *Process {
	t.Helper()
	o := ProcessOptions{
		UID:         "push-node-3-84213-9f2c7a1b",
		PID:         84213,
		Version:     "1.2.3",
		ClusterMode: true,
		Limits: push.StatsLimits{
			MaxPayload:            1048576,
			MaxConnPerChannel:     100,
			MaxMessagesPerRequest: 100,
			MaxChannelsPerRequest: 100,
		},
		Counters: newTestCounters(noon),
		Channels: func() int { return 0 },
		Presence: pr,
	}
	for _, f := range tune {
		f(&o)
	}
	return NewProcess(o)
}

// Запись собирается из трёх источников: неизменных свойств процесса, реестра
// соединений (channels) и счётчиков (docs/compatibility.md §9.2).
func TestSnapshotCollectsProcessCountersAndChannels(t *testing.T) {
	counters := newTestCounters(noon)
	counters.WebSocketOpened()
	counters.WebSocketOpened()
	counters.PollingOpened()
	counters.Message("im_message")
	counters.Request("channelStats")

	p := testProcess(t, &fakePresence{}, func(o *ProcessOptions) {
		o.Counters = counters
		o.Channels = func() int { return 7 }
	})

	got := p.Snapshot()
	require.Equalf(t, "push-node-3-84213-9f2c7a1b", got.UID, "запись обязана нести uid процесса (ADR-0019)")
	require.Equalf(t, 84213, got.PID, "запись обязана нести pid процесса")
	require.Equalf(t, "1.2.3", got.Version, "запись обязана нести версию сборки (NFR-30)")
	require.Truef(t, got.ClusterMode, "режим кластера обязан доезжать до записи")
	require.Equalf(t, 7, got.Channels, "число каналов обязано браться из реестра соединений")
	require.Equalf(t, 2, got.Websockets, "живые WebSocket-соединения обязаны попадать в запись")
	require.Equalf(t, 1, got.Pollings, "живые опросы обязаны попадать в запись")
	require.Equalf(
		t,
		map[string]int64{"im_message": 1},
		got.Daily.Messages,
		"суточные сообщения обязаны попадать в запись",
	)
	require.Equalf(
		t,
		map[string]int64{"channelStats": 1},
		got.Daily.Requests,
		"суточные запросы обязаны попадать в запись",
	)
	require.Equalf(t, 1048576, got.Limits.MaxPayload, "лимиты процесса обязаны попадать в запись")
}

// Публикация кладёт в реестр присутствия ровно текущий снимок: по нему
// остальные процессы и увидят этот (FR-40).
func TestPublishStoresSnapshot(t *testing.T) {
	pr := &fakePresence{}
	p := testProcess(t, pr, func(o *ProcessOptions) { o.Channels = func() int { return 3 } })

	require.NoErrorf(t, p.Publish(t.Context()), "публикация записи процесса обязана проходить")
	require.Lenf(t, pr.published, 1, "публикация обязана дойти до реестра ровно одна")
	require.Equalf(t, "push-node-3-84213-9f2c7a1b", pr.published[0].UID, "запись обязана быть про этот процесс")
	require.Equalf(t, 3, pr.published[0].Channels, "запись обязана нести число каналов на момент публикации")
}

// Отказ реестра — отказ публикации: молчать о нём нельзя (NFR-13), а решать,
// что с ним делать, — дело вызывающего цикла.
func TestPublishReportsPresenceFailure(t *testing.T) {
	pr := &fakePresence{publishErr: errors.New("реестр недоступен")}
	p := testProcess(t, pr)

	require.Errorf(t, p.Publish(t.Context()), "отказ реестра обязан доезжать до вызывающего")
}

// Ответ /server-stat/ — это записи всех живых процессов из реестра, а не
// только своя: одна запись на процесс, не на слушатель (§9.2).
func TestJSONEncodesLivingProcesses(t *testing.T) {
	other := contractStats()
	other.UID = "push-node-4-90001-1a2b3c4d"
	other.PID = 90001
	pr := &fakePresence{living: []push.ProcessStats{contractStats(), other}}

	body, err := testProcess(t, pr).JSON(t.Context())
	require.NoErrorf(t, err, "выдача статистики обязана собираться")
	require.Equalf(t, 2, countRecords(body), "в выдаче обязаны быть оба живых процесса")
}

// Процесс, переставший публиковаться, исчезает из выдачи не позже чем через
// online_ttl + online_delta с момента последней публикации — 130 секунд на
// умолчаниях FR-33 (FR-40). Срок судит драйвер, а выдача обязана его
// показывать: между ними нет ни кэша, ни собственного среза.
func TestJSONForgetsProcessAfterOnlineHorizon(t *testing.T) {
	const (
		onlineTTL   = 120 * time.Second
		onlineDelta = 10 * time.Second
	)
	clock := &fixedClock{now: noon()}
	pr := memory.NewPresence(memory.PresenceOptions{
		OnlineTTL: onlineTTL, OnlineDelta: onlineDelta, Now: clock.Now,
	})
	p := testProcess(t, pr)
	require.NoErrorf(t, p.Publish(t.Context()), "публикация записи процесса обязана проходить")

	clock.set(noon().Add(onlineTTL + onlineDelta - time.Second))
	body, err := p.JSON(t.Context())
	require.NoErrorf(t, err, "выдача статистики обязана собираться")
	require.Equalf(t, 1, countRecords(body), "до истечения срока процесс обязан быть в выдаче")

	clock.set(noon().Add(onlineTTL + onlineDelta + time.Second))
	body, err = p.JSON(t.Context())
	require.NoErrorf(t, err, "выдача статистики обязана собираться")
	require.Equalf(t, "[]", body, "через online_ttl + online_delta запись обязана исчезнуть из выдачи")
}

// Реестр недоступен — выдавать нечего: пустой массив вместо отказа скрыл бы от
// эксплуатанта именно тот случай, ради которого он и смотрит /server-stat/.
func TestJSONReportsPresenceFailure(t *testing.T) {
	pr := &fakePresence{readErr: errors.New("реестр недоступен")}

	_, err := testProcess(t, pr).JSON(t.Context())
	require.Errorf(t, err, "отказ чтения реестра обязан доезжать до вызывающего")
}

// Отказ реестра присутствия на записи процесса до шага 13 был виден только
// логом цикла публикации, а на чтении живых — телом ответа 500. Счётчик нужен
// обоим: по нему видно, что кластер разъехался, и тогда, когда /server-stat/
// никто не запрашивает (NFR-13, NFR-16).
func TestPresenceFailuresOfProcessRecordAreCounted(t *testing.T) {
	m := NewMetrics()
	pr := &fakePresence{
		publishErr: errors.New("присутствие недоступно"),
		readErr:    errors.New("присутствие недоступно"),
	}
	p := testProcess(t, pr, func(o *ProcessOptions) { o.Metrics = m })

	require.Errorf(t, p.Publish(t.Context()), "отказ публикации обязан доходить до вызывающего цикла")
	_, err := p.JSON(t.Context())
	require.Errorf(t, err, "отказ чтения живых процессов обязан доходить до маршрута")

	body := scrape(t, m)
	assert.Containsf(t, body, `bsetup_push_driver_errors_total{driver="presence",op="publish_stats"} 1`,
		"неудачная публикация записи процесса обязана считаться, получено:\n%s", body)
	assert.Containsf(t, body, `bsetup_push_driver_errors_total{driver="presence",op="processes"} 1`,
		"неудачное чтение живых процессов обязано считаться, получено:\n%s", body)
}

// Штатная остановка снимает запись своего процесса — по своему uid, — а отказ
// снятия доходит до вызывающего и считается, как и прочие отказы реестра
// процессов (П6-17, NFR-13).
func TestProcessRemovesOwnRecord(t *testing.T) {
	m := NewMetrics()
	pr := &fakePresence{}
	p := testProcess(t, pr, func(o *ProcessOptions) { o.Metrics = m })

	require.NoErrorf(t, p.Remove(t.Context()), "снятие записи обязано пройти")
	assert.Equalf(t, []string{"push-node-3-84213-9f2c7a1b"}, pr.removed, "снимается запись своего процесса, и только она")

	pr.removeErr = errors.New("присутствие недоступно")
	require.Errorf(t, p.Remove(t.Context()), "отказ снятия обязан доходить до вызывающего")
	assert.Containsf(t, scrape(t, m), `bsetup_push_driver_errors_total{driver="presence",op="remove_stats"} 1`,
		"неудачное снятие записи процесса обязано считаться")
}
