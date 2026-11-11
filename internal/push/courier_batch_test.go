package push

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Отправитель в шину забирает из очереди все готовые конверты и отправляет их
// одной операцией, в порядке mid (ADR-0053). По конверту с ожиданием ответа
// межинстансная доставка упиралась в потолок около 1/RTT на арендатора, а
// выше него очередь шины росла до переполнения и теряла конверты при
// исправном Redis (финальная проверка, Ф-В2).

// queueBehindStuckBus публикует одно сообщение, дожидается, пока его конверт
// повиснет в шине, и публикует ещё n: их конверты копятся в очереди
// отправителя.
func queueBehindStuckBus(t *testing.T, core *Core, bus *stuckBus, n int) {
	t.Helper()
	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"публикация встала за зависшей шиной")
	require.NoErrorf(t, err, "первая публикация обязана исполниться")
	<-bus.entered
	for i := range n {
		err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
			"публикация встала за зависшей шиной")
		require.NoErrorf(t, err, "публикация %d обязана исполниться, пока шина висит", i+2)
	}
}

// Конверты, накопившиеся, пока шина отвечала на прошлую пачку, уходят одной
// пачкой, и порядок mid внутри неё — порядок рассылки (I1).
func TestCourierSendsQueuedEnvelopesAsOneBatchInMidOrder(t *testing.T) {
	bus := newStuckBus(t)
	core := newCore(t, Options{Bus: bus})
	const queued = 10

	queueBehindStuckBus(t, core, bus, queued)
	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "отпущенная шина обязана дослать очередь")

	assert.Equalf(t, []int{1, queued}, bus.batchSizes(),
		"висевший конверт ушёл один, а накопившиеся за ним %d — одной пачкой, а не по одному с ожиданием ответа", queued)
	var last protocol.MessageID
	for i, env := range bus.envelopes() {
		id, err := protocol.MessageIDFromBytes(env.Message.GetId())
		require.NoErrorf(t, err, "mid конверта обязан разбираться")
		require.Positivef(t, id.Compare(last), "конверт %d: mid %s после %s — пачка хранит порядок mid", i, id, last)
		last = id
	}
}

// failingAfterStuckBus — шина, которая висит на первой пачке, пока её не
// отпустят, а затем отказывает каждой пачке целиком.
type failingAfterStuckBus struct {
	*stuckBus
	mu      sync.Mutex
	batches []int
}

func (b *failingAfterStuckBus) Publish(ctx context.Context, envs ...Envelope) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	b.mu.Lock()
	b.batches = append(b.batches, len(envs))
	b.mu.Unlock()
	return errors.New("шина отказала пачке")
}

func (b *failingAfterStuckBus) sizes() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.batches...)
}

// Отказ пачки учитывается так же, как отказ одного конверта: метрика отказов
// шины растёт на каждый её конверт — какие из них дошли, неизвестно, — а
// журнал получает одну запись на окно (П6-12).
func TestFailedBatchCountsEachEnvelope(t *testing.T) {
	bus := &failingAfterStuckBus{stuckBus: newStuckBus(t)}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Bus: bus, Metrics: spy, Logger: sink.logger()})
	const queued = 10

	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"публикация встала за зависшей шиной")
	require.NoErrorf(t, err, "первая публикация обязана исполниться")
	<-bus.entered
	for i := range queued {
		err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
			"публикация встала за зависшей шиной")
		require.NoErrorf(t, err, "публикация %d обязана исполниться", i+2)
	}
	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть и при отказе")

	require.Equalf(t, []int{1, queued}, bus.sizes(), "накопившиеся конверты уходят одной пачкой")
	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, 1+queued, countOf(failures, "bus/publish"),
		"отказ пачки — отказ каждого её конверта, получено %v", failures)
	assert.Equalf(t, 1, strings.Count(sink.String(), "публикация на шину не удалась"),
		"две отказавшие пачки подряд — одна запись в журнале, журнал: %s", sink.String())
}

// Глубина очереди шины видна метрикой по арендатору, считая отправляемую
// пачку: отставание шины заметно раньше, чем очередь переполнится.
func TestBusQueueDepthIsObservable(t *testing.T) {
	bus := newStuckBus(t)
	spy := &metricsSpy{}
	core := newCore(t, Options{Bus: bus, Metrics: spy})
	const queued = 4

	queueBehindStuckBus(t, core, bus, queued)
	depth := spy.busQueueDepths(testTenant(t).ID)
	require.NotEmptyf(t, depth, "глубина очереди шины обязана сообщаться")
	assert.Equalf(t, 1+queued, depth[len(depth)-1], "в очереди — висящий конверт и %d за ним", queued)

	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "отпущенная шина обязана дослать очередь")
	depth = spy.busQueueDepths(testTenant(t).ID)
	assert.Zerof(t, depth[len(depth)-1], "опустевшая очередь шины — ноль")
}
