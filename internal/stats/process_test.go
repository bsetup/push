package stats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// fakePresence — реестр процессов, каким его видит статистика: то, что ей
// отдали, она и публикует, а что велели снять — снимает.
type fakePresence struct {
	published []push.ProcessStats
	removed   []string
	publishErr,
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

func testProcess(t *testing.T, pr Presence, tune ...func(*ProcessOptions)) *Process {
	t.Helper()
	o := ProcessOptions{
		UID:         "push-node-3-84213-9f2c7a1b",
		PID:         84213,
		Version:     "1.2.3",
		ClusterMode: true,
		Counters:    NewCounters(),
		Channels:    func() int { return 0 },
		Presence:    pr,
	}
	for _, f := range tune {
		f(&o)
	}
	return NewProcess(o)
}

// Запись собирается из трёх источников: неизменных свойств процесса, реестра
// соединений (channels) и счётчиков соединений.
func TestSnapshotCollectsProcessCountersAndChannels(t *testing.T) {
	counters := NewCounters()
	counters.WebSocketOpened()
	counters.WebSocketOpened()
	counters.PollingOpened()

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

// Отказ реестра присутствия на записи процесса до шага 13 был виден только
// логом цикла публикации. Счётчик нужен: по нему видно, что кластер
// разъехался, и тогда, когда журнал никто не читает (NFR-13, NFR-16).
func TestPresenceFailuresOfProcessRecordAreCounted(t *testing.T) {
	m := NewMetrics()
	pr := &fakePresence{publishErr: errors.New("присутствие недоступно")}
	p := testProcess(t, pr, func(o *ProcessOptions) { o.Metrics = m })

	require.Errorf(t, p.Publish(t.Context()), "отказ публикации обязан доходить до вызывающего цикла")

	body := scrape(t, m)
	assert.Containsf(t, body, `bsetup_push_driver_errors_total{driver="presence",op="publish_stats"} 1`,
		"неудачная публикация записи процесса обязана считаться, получено:\n%s", body)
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
