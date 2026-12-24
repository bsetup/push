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

type failingAfterStuckBus struct {
	*stuckBus
	mu       sync.Mutex
	failures int
	attempts []int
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
	b.attempts = append(b.attempts, len(envs))
	fail := len(b.attempts) <= b.failures
	b.mu.Unlock()
	if fail {
		return errors.New("шина отказала пачке")
	}
	return b.fakeBus.Publish(ctx, envs...)
}

func (b *failingAfterStuckBus) sizes() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.attempts...)
}

func TestFailedBatchIsCountedOnceAndEachRetry(t *testing.T) {
	const queued, failed = 10, 3
	bus := &failingAfterStuckBus{stuckBus: newStuckBus(t), failures: failed}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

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
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть, когда шина начнёт принимать")

	require.Equalf(t, []int{1, 1, 1, 1, queued}, bus.sizes(),
		"висевшая пачка отказала %d раз и ушла четвёртой попыткой, накопившиеся — одной пачкой следом", failed)
	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, 1, countOf(failures, "bus/publish"),
		"отказ пачки — один отказ драйвера, не на конверт и не на попытку, получено %v", failures)
	retries, _ := spy.courierEvents()
	assert.Equalf(t, failed, retries, "каждая попытка сверх первой считается повтором")
	assert.Equalf(t, 1, strings.Count(sink.String(), "публикация на шину не удалась"),
		"три отказа подряд — одна запись в журнале, журнал: %s", sink.String())
}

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
