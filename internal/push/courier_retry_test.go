package push

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type outageBus struct {
	*fakeBus
	down     atomic.Bool
	attempts atomic.Int64

	mu sync.Mutex
	at []time.Time
}

func newOutageBus() *outageBus {
	b := &outageBus{fakeBus: newFakeBus()}
	b.down.Store(true)
	return b
}

func (b *outageBus) Publish(ctx context.Context, envs ...Envelope) error {
	b.attempts.Add(1)
	b.mu.Lock()
	b.at = append(b.at, time.Now())
	b.mu.Unlock()
	if b.down.Load() {
		return errors.New("шина лежит")
	}
	return b.fakeBus.Publish(ctx, envs...)
}

func (b *outageBus) pauses() []time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []time.Duration
	for i := 1; i < len(b.at); i++ {
		out = append(out, b.at[i].Sub(b.at[i-1]))
	}
	return out
}

func (b *outageBus) awaitAttempts(t *testing.T, n int64, what string) {
	t.Helper()
	assert.Eventually(t, func() bool { return b.attempts.Load() >= n }, 5*time.Second, time.Millisecond)
	require.GreaterOrEqualf(t, b.attempts.Load(), n, "%s: столько попыток публикации за 5 с", what)
}

const quickRetry = time.Millisecond

func seqsOf(envs []Envelope) []uint64 {
	seqs := make([]uint64, 0, len(envs))
	for _, env := range envs {
		seqs = append(seqs, env.Seq)
	}
	return seqs
}

func publishN(t *testing.T, core *Core, n int) {
	t.Helper()
	for i := range n {
		_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
		require.NoErrorf(t, err, "публикация %d обязана исполниться и при лежащей шине", i+1)
	}
}

func TestFailedBusBatchIsRetriedInOrder(t *testing.T) {
	bus := newOutageBus()
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

	publishN(t, core, 1)
	bus.awaitAttempts(t, 3, "отказавшая пачка обязана повторяться, пока шина лежит")
	publishN(t, core, 4)
	bus.down.Store(false)
	require.NoErrorf(t, core.Drain(t.Context()), "поднятая шина обязана принять пачку в повторе и очередь за ней")

	assert.Equalf(t, []uint64{1, 2, 3, 4, 5}, seqsOf(bus.envelopes()),
		"каждый конверт уходит на шину один раз и по порядку номеров: пачка в повторе — первой")
	assert.Equalf(t, []int{1, 4}, bus.batchSizes(),
		"пачка в повторе уходит такой, какой отказала, накопившиеся за повтор — следом одной пачкой")
	_, unsent := spy.courierEvents()
	assert.Emptyf(t, unsent, "ни один конверт не сброшен")
	assert.NotContainsf(t, sink.String(), "конверты не отправлены на шину",
		"записи о сбросе нет: ничего не сброшено, журнал: %s", sink.String())
}

func TestOverflowDuringRetryLeavesSequenceGap(t *testing.T) {
	bus := newOutageBus()
	spy := &metricsSpy{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, BusQueueMessages: 3, BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

	publishN(t, core, 1)
	bus.awaitAttempts(t, 2, "отказавшая пачка обязана быть в повторе")
	publishN(t, core, 4)
	bus.down.Store(false)
	require.NoErrorf(t, core.Drain(t.Context()), "поднятая шина обязана принять очередь")
	publishN(t, core, 1)
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	assert.Equalf(t, []uint64{1, 2, 3, 6}, seqsOf(bus.envelopes()),
		"сброшенные за повтор четвёртый и пятый расходуют номера: на шине дырка между 3 и 6")
	_, unsent := spy.courierEvents()
	assert.Equalf(t, 2, unsent[BusUnsentOverflow], "не поместившиеся за повтор считаются по причине overflow")
}

// Задержка первой публикации позволяет собрать вторую пачку из нескольких конвертов.
type secondBatchBus struct {
	*stuckBus
	calls  atomic.Int64
	second func() error
}

func (b *secondBatchBus) Publish(ctx context.Context, envs ...Envelope) error {
	switch b.calls.Add(1) {
	case 1:
		return b.stuckBus.Publish(ctx, envs...)
	case 2:
		return b.second()
	}
	return b.fakeBus.Publish(ctx, envs...)
}

func failSecondBatch(t *testing.T, core *Core, bus *secondBatchBus) {
	t.Helper()
	publishN(t, core, 1)
	<-bus.entered
	publishN(t, core, 2)
	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")
	publishN(t, core, 1)
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")
}

// Повтор неотправляемой пачки заблокировал бы очередь арендатора навсегда.
func TestUnsendableBatchIsDroppedNotRetried(t *testing.T) {
	bus := &secondBatchBus{stuckBus: newStuckBus(t), second: func() error {
		return fmt.Errorf("%w: тело не кодируется", ErrUnsendable)
	}}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

	failSecondBatch(t, core, bus)

	assert.Equalf(t, []uint64{1, 4}, seqsOf(bus.envelopes()),
		"отвергнутая пачка второго и третьего не повторяется, четвёртый уходит следом")
	assert.Equalf(t, int64(3), bus.calls.Load(), "отвергнутая пачка не повторяется: три пачки — три попытки")
	retries, unsent := spy.courierEvents()
	assert.Zerof(t, retries, "повторов нет")
	assert.Equalf(t, 2, unsent[BusUnsentRefused], "каждый конверт отвергнутой пачки считается по причине refused")
	assert.Containsf(t, sink.String(), "тело не кодируется", "запись о сбросе несёт отказ драйвера: %s", sink.String())
}

// Виртуальные часы позволяют проверить долгую серию пауз без ожидания.
func TestBusRetryPauseDoublesUpToCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := newOutageBus()
		core := newCore(t, Options{Bus: bus})

		publishN(t, core, 1)
		time.Sleep(time.Minute)
		bus.down.Store(false)
		require.NoErrorf(t, core.Drain(t.Context()), "поднятая шина обязана принять пачку в повторе")

		ms := time.Millisecond
		want := []time.Duration{100 * ms, 200 * ms, 400 * ms, 800 * ms, 1600 * ms, 3200 * ms, 5000 * ms, 5000 * ms}
		got := bus.pauses()
		require.GreaterOrEqualf(t, len(got), len(want), "за минуту лежащей шины попыток не меньше %d: %v",
			len(want)+1, got)
		assert.Equalf(t, want, got[:len(want)], "пауза удваивается от 100 мс до потолка 5 с: %v", got)
		for i, d := range got {
			assert.LessOrEqualf(t, d, 5*time.Second, "пауза %d упирается в потолок 5 с: %v", i, got)
		}
	})
}
