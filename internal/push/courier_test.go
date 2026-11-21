package push

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
)

// Шина отделена от конвейера публикаций (шапка courier.go, ADR-0039):
// зависшая шина не задерживает ни записи, ни локальной доставки, и отказ шины
// не выводит узел из строя (ADR-0027).

// stuckBus — шина, публикация которой висит, пока тест её не отпустит (или
// не истечёт срок): так выглядит Redis за полуоткрытым TCP.
type stuckBus struct {
	*fakeBus
	release chan struct{}
	once    sync.Once
	entered chan struct{}
}

func newStuckBus(t *testing.T) *stuckBus {
	t.Helper()
	b := &stuckBus{fakeBus: newFakeBus(), release: make(chan struct{}), entered: make(chan struct{}, 1)}
	t.Cleanup(b.open)
	return b
}

func (b *stuckBus) open() { b.once.Do(func() { close(b.release) }) }

func (b *stuckBus) Publish(ctx context.Context, envs ...Envelope) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.fakeBus.Publish(ctx, envs...)
}

// Зависшая шина не держит ни запись, ни локальную доставку: публикации
// исполняются, подписчик их получает, история их хранит — пока первый конверт
// всё ещё висит в шине.
func TestHangingBusDoesNotHoldLocalDeliveryOrStore(t *testing.T) {
	bus := newStuckBus(t)
	store := newFakeStore()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Bus: bus, Hub: h})
	conn := h.Add(testTenant(t).ID, deliveryRefs(t), 0)

	for i := range 5 {
		err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
			"публикация встала за зависшей шиной")
		require.NoErrorf(t, err, "публикация %d обязана исполниться при зависшей шине", i)
	}

	assert.Lenf(t, store.appends(), 5, "все пять сообщений обязаны лечь в историю, пока шина висит")
	for i := range 5 {
		assert.NotNilf(t, receive(t, conn).GetId(), "сообщение %d обязано дойти до локального подписчика", i)
	}
	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "отпущенная шина обязана дослать очередь")
	assert.Lenf(t, bus.envelopes(), 5, "все пять конвертов уходят на шину, когда она оживает")
}

// Конверты уходят на шину в порядке mid при нескольких издателях сразу: I1
// держится и для шины — приёмник в другом инстансе рассылает в том же порядке.
func TestBusReceivesEnvelopesInMidOrder(t *testing.T) {
	bus := newFakeBus()
	core := newCore(t, Options{Bus: bus})

	var wg sync.WaitGroup
	errs := make(chan error, 8*20)
	for range 8 {
		reqs := make([]PublishRequest, 0, 20)
		for range 20 {
			reqs = append(reqs, publishBatch(t, 1, 1))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, req := range reqs {
				_, err := core.Publish(context.Background(), req)
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoErrorf(t, err, "публикация обязана исполниться")
	}
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	sent := bus.envelopes()
	require.Lenf(t, sent, 160, "на шину уходит конверт на каждое сообщение")
	var last protocol.MessageID
	for i, env := range sent {
		id, err := protocol.MessageIDFromBytes(env.Message.GetId())
		require.NoErrorf(t, err, "mid конверта обязан разбираться")
		require.Positivef(
			t,
			id.Compare(last),
			"конверт %d: mid %s после %s — порядок шины обязан быть порядком mid",
			i,
			id,
			last,
		)
		last = id
	}
}

// Очередь шины ограничена: при зависшей шине сверх предела (BusQueueMessages)
// конверт не уходит никому, и об этом остаются запись error и счётчик
// неотправленных конвертов. Запись и локальная доставка при этом не меняются.
func TestFullBusQueueDropsEnvelopeLoudly(t *testing.T) {
	bus := newStuckBus(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	store := newFakeStore()
	core := newCore(t, Options{Store: store, Bus: bus, Metrics: spy, Logger: sink.logger(), BusQueueMessages: 3})

	for i := range 5 {
		err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
			"публикация встала за полной очередью шины")
		require.NoErrorf(t, err, "публикация %d обязана исполниться и при полной очереди шины", i)
		if i == 0 {
			<-bus.entered
		}
	}

	_, unsent := spy.courierEvents()
	assert.Equalf(t, 2, unsent[BusUnsentOverflow],
		"предел три, считая висящий в шине конверт: четвёртый и пятый не поместились — "+
			"каждый считается неотправленным по причине overflow, получено %v", unsent)
	_, _, _, failures := spy.snapshot()
	assert.Zerof(t, countOf(failures, "bus/publish"),
		"полная очередь — не отказ драйвера: шина висит, но не отказала, получено %v", failures)
	assert.Containsf(t, sink.String(), "очередь шины полна", "отброшенный конверт обязан оставить запись в журнале")
	assert.Lenf(t, store.appends(), 5, "запись в историю от очереди шины не зависит")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishOK, PublishOK, PublishOK, PublishOK, PublishOK}, published,
		"исход публикации — запись и локальная доставка — отказом шины не меняется")
}

// Очередь шины ограничена и байтами тел: defaultBusQueueMessages конвертов по
// max_payload занимали бы гигабайты, и предел по числу от этого не спасает.
// Поэтому есть предел в байтах, defaultBusQueueBytes.
func TestBusQueueIsBoundedByBytes(t *testing.T) {
	bus := newStuckBus(t)
	spy := &metricsSpy{}
	core := newCore(t, Options{Bus: bus, Metrics: spy, BusQueueBytes: 1000})

	publish := func(size int, what string) {
		t.Helper()
		err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, size)), 2*time.Second,
			"публикация встала за зависшей шиной")
		require.NoErrorf(t, err, what)
	}
	publish(400, "первое сообщение уходит в шину и висит")
	<-bus.entered
	publish(600, "тысяча байт тел, считая висящий конверт, помещается в очередь шины")
	publish(1, "публикация исполняется и при полной очереди шины")

	_, unsent := spy.courierEvents()
	assert.Equalf(t, 1, unsent[BusUnsentOverflow],
		"байт сверх предела очереди шины — конверт не отправлен по причине overflow, получено %v", unsent)
}

// Остановка ждёт и очередь шины в пределах своего срока: конверт, ещё не
// ушедший на шину, терялся бы с закрытием драйвера. Не дождавшись к сроку,
// отказ называет очередь шины; что тогда с конвертами — courier_drain_test.go.
func TestDrainWaitsForBusQueueWithinDeadline(t *testing.T) {
	bus := newStuckBus(t)
	core := newCore(t, Options{Bus: bus})
	publishN(t, core, 1)
	<-bus.entered
	done := make(chan error, 1)
	go func() { done <- core.Drain(t.Context()) }()
	bus.open()
	require.NoErrorf(t, outcome(t, done, 2*time.Second, "Drain не отпустила ушедшая очередь шины"),
		"ушедший конверт отпускает Drain")
	assert.Lenf(t, bus.envelopes(), 1, "конверт обязан уйти на шину раньше возврата Drain")

	stuck := newStuckBus(t)
	late := newCore(t, Options{Bus: stuck})
	publishN(t, late, 1)
	<-stuck.entered
	drained := drainWithin(t, late, 20*time.Millisecond)
	require.ErrorIsf(t, drained, context.DeadlineExceeded, "висящий конверт держит Drain до срока")
	assert.Containsf(t, drained.Error(), "очередь шины арендатора",
		"отказ называет, чья очередь не опустела: здесь — шина, потеряны конверты остальным инстансам, получено %q", drained)
}

func countOf(list []string, want string) int {
	n := 0
	for _, s := range list {
		if strings.EqualFold(s, want) {
			n++
		}
	}
	return n
}

// Паника драйвера шины не роняет процесс и не клинит отправителя. Пачку,
// упавшую с паникой, отправитель не повторяет: паника может повториться на
// каждой попытке, и повтор держал бы очередь арендатора. Пачка сбрасывается —
// отказ драйвера и каждый её конверт считаются, номера израсходованы, — и
// следующий конверт уходит.
func TestPanickingBusDoesNotStopCourier(t *testing.T) {
	bus := &secondBatchBus{stuckBus: newStuckBus(t), second: func() error { panic("шина сломалась") }}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

	failSecondBatch(t, core, bus)

	assert.Equalf(t, []uint64{1, 4}, seqsOf(bus.envelopes()),
		"пачка второго и третьего упала с паникой и не повторяется, четвёртый уходит следом")
	assert.Equalf(t, int64(3), bus.calls.Load(), "пачка с паникой не повторяется: три пачки — три попытки")
	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, 1, countOf(failures, "bus/publish"), "паника считается отказом шины, получено %v", failures)
	retries, unsent := spy.courierEvents()
	assert.Zerof(t, retries, "пачка с паникой не повторяется")
	assert.Equalf(t, 2, unsent[BusUnsentPanic], "каждый конверт пачки с паникой считается по причине panic")
	assert.Containsf(t, sink.String(), "шина сломалась", "запись о панике несёт её значение")
}
