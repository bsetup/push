package push

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *logSink) logger() *slog.Logger { return slog.New(slog.NewTextHandler(s, nil)) }

type hangingStore struct{ *fakeStore }

func (s *hangingStore) Commit(ctx context.Context, _ string, _ []Draft) ([]protocol.MessageID, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type gatedNext struct {
	*fakeStore
	once    sync.Once
	held    chan struct{}
	release chan struct{}
	calls   int
	mu      sync.Mutex
}

func newGatedNext(t *testing.T) *gatedNext {
	t.Helper()
	g := &gatedNext{fakeStore: newFakeStore(), held: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (s *gatedNext) open() { s.once.Do(func() { close(s.release) }) }

func (s *gatedNext) Commit(ctx context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if first {
		close(s.held)
		<-s.release
	}
	return s.fakeStore.Commit(ctx, tn, drafts)
}

func (s *gatedNext) nextCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func publishBatch(t *testing.T, n, size int) PublishRequest {
	t.Helper()
	msgs := make([]*pb.IncomingMessage, 0, n)
	for range n {
		msgs = append(msgs, message(strings.Repeat("x", size), 60, privateReceiver(t, chanPrivate)))
	}
	return request(t, Trusted, batch(incoming(msgs...)))
}

func outcome(t *testing.T, done <-chan error, limit time.Duration, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("%s: исхода нет за %s", what, limit)
		return nil
	}
}

func runAsync(ctx context.Context, core *Core, req PublishRequest) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := core.Publish(ctx, req)
		done <- err
	}()
	return done
}

func TestQueueIsBoundedByMessageCount(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Metrics: spy, Logger: sink.logger()})

	const limit = 10_000
	var waits []<-chan error
	waits = append(waits, runAsync(context.Background(), core, publishBatch(t, 100, 1)))
	<-store.held
	for range limit/100 - 1 {
		waits = append(waits, runAsync(context.Background(), core, publishBatch(t, 100, 1)))
	}
	spy.waitQueued(t, testTenant(t).ID, limit)

	err := outcome(t, runAsync(t.Context(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"сообщение сверх предела встало в очередь за стоящим конвейером")
	require.ErrorIsf(t, err, ErrQueueFull, "сообщение сверх предела обязано отвергаться")
	assert.Equalf(t, 1, store.nextCalls(), "отказ очереди случается до выдачи mid")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishOverflow}, published, "отвергнутое сообщение считается исходом overflow")
	assert.Containsf(t, sink.String(), "публикация отвергнута до выдачи mid",
		"отказ очереди обязан оставить запись в журнале")

	store.open()
	for i, w := range waits {
		require.NoErrorf(t, <-w, "принятый батч %d обязан исполниться", i)
	}
	spy.waitQueued(t, testTenant(t).ID, 0)
}

func TestQueueIsBoundedByBytes(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Metrics: spy, QueueBytes: 1000})

	first := runAsync(context.Background(), core, publishBatch(t, 1, 400))
	<-store.held
	second := runAsync(context.Background(), core, publishBatch(t, 1, 600))
	spy.waitQueued(t, testTenant(t).ID, 2)

	err := outcome(t, runAsync(t.Context(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"байт сверх предела встал в очередь за стоящим конвейером")
	require.ErrorIsf(t, err, ErrQueueFull, "байт сверх предела обязан отвергаться")

	store.open()
	require.NoErrorf(t, <-first, "принятая группа обязана исполниться")
	require.NoErrorf(t, <-second, "принятая группа обязана исполниться")
}

func TestQueueAdmitsOversizedBatchWhenEmpty(t *testing.T) {
	core := newCore(t, Options{QueueMessages: 2, QueueBytes: 10})

	_, err := core.Publish(t.Context(), publishBatch(t, 3, 20))

	require.NoErrorf(t, err, "батч крупнее предела в пустую очередь обязан приниматься")
}

func TestHangingStoreFailsWithinOpTimeout(t *testing.T) {
	const opTimeout = 50 * time.Millisecond
	spy := &metricsSpy{}
	core := newCore(t, Options{
		Store:        &hangingStore{fakeStore: newFakeStore()},
		StoreTimeout: opTimeout,
		Metrics:      spy,
	})

	start := time.Now()
	first := runAsync(context.Background(), core, publishBatch(t, 1, 1))
	second := runAsync(context.Background(), core, publishBatch(t, 1, 1))
	require.Errorf(t, outcome(t, first, 2*time.Second, "зависшая фиксация не отказала"),
		"зависшая фиксация обязана отказать")
	require.Errorf(t, outcome(t, second, 2*time.Second, "конвейер встал за зависшей фиксацией"),
		"следующая публикация обязана отказать, а не ждать вечно")
	elapsed := time.Since(start)

	assert.GreaterOrEqualf(t, elapsed, opTimeout, "отказ приходит не раньше срока операции")
	assert.Lessf(t, elapsed, 40*opTimeout, "два отказа подряд укладываются в два срока с запасом, прошло %s", elapsed)
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishUnknown, PublishUnknown}, published,
		"фиксация, не уложившаяся в срок, — исход неизвестен у каждого сообщения")
}

type ctxBus struct{ *fakeBus }

func (b ctxBus) Publish(ctx context.Context, envs ...Envelope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.fakeBus.Publish(ctx, envs...)
}

func TestCanceledWaiterDoesNotCancelPublication(t *testing.T) {
	store := newGatedNext(t)
	bus := ctxBus{newFakeBus()}
	sink := &logSink{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Bus: bus, Hub: h, Logger: sink.logger()})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	ctx, cancel := context.WithCancel(context.Background())
	waiter := runAsync(ctx, core, publishBatch(t, 1, 1))
	<-store.held
	cancel()
	require.ErrorIsf(t, outcome(t, waiter, 2*time.Second, "ожидающий не ушёл по отмене"), context.Canceled,
		"ожидающий обязан уйти по своей отмене")

	store.open()
	assert.NotNilf(t, receive(t, conn).GetId(), "сообщение обязано исполниться без ожидающего")
	require.NoErrorf(t, core.Drain(t.Context()), "конвейер обязан опустеть")
	assert.Lenf(t, bus.envelopes(), 1, "конверт обязан уйти на шину")
	assert.NotContainsf(t, sink.String(), "публикация на шину не удалась",
		"отмена ожидающего не доходит до шины — ложного ERROR быть не должно")
}

func TestBatchIsIssuedAsOneGroupInBatchOrder(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	first := runAsync(context.Background(), core, request(t, Trusted, batch(
		incoming(message("a1", 60, privateReceiver(t, chanPrivate)), message("a2", 60, privateReceiver(t, chanPrivate))),
		incoming(message("a3", 60, privateReceiver(t, chanPrivate))),
	)))
	<-store.held
	second := runAsync(context.Background(), core, request(t, Trusted, batch(
		incoming(message("b1", 60, privateReceiver(t, chanPrivate)), message("b2", 60, privateReceiver(t, chanPrivate))),
	)))
	spy.waitQueued(t, testTenant(t).ID, 5)

	store.open()
	require.NoErrorf(t, <-first, "первый батч обязан исполниться")
	require.NoErrorf(t, <-second, "второй батч обязан исполниться")

	var bodies []string
	var last protocol.MessageID
	for range 5 {
		m := receive(t, conn)
		bodies = append(bodies, m.GetBody())
		id, err := protocol.MessageIDFromBytes(m.GetId())
		require.NoErrorf(t, err, "mid обязан разбираться")
		assert.Positivef(t, id.Compare(last), "mid растут в порядке доставки: %s после %s", id, last)
		last = id
	}
	assert.Equalf(t, []string{"a1", "a2", "a3", "b1", "b2"}, bodies, "батч доставляется подряд и в своём порядке")
}

func TestDrainWaitsForOrphanedGroupWithinDeadline(t *testing.T) {
	store := newGatedNext(t)
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Logger: sink.logger()})

	ctx, cancel := context.WithCancel(context.Background())
	waiter := runAsync(ctx, core, publishBatch(t, 1, 1))
	<-store.held
	cancel()
	require.Errorf(t, outcome(t, waiter, 2*time.Second, "ожидающий не ушёл по отмене"),
		"ожидающий обязан уйти по своей отмене")

	short, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	err := core.Drain(short)
	require.ErrorIsf(t, err, context.DeadlineExceeded, "незавершённая группа держит Drain до срока")
	assert.Containsf(t, err.Error(), "очередь конвейера публикаций",
		"отказ называет, чья очередь не опустела: здесь — конвейер, потеряны сообщения, получено %q", err)
	assert.NotContainsf(t, sink.String(), "конверты не отправлены на шину",
		"очередь шины пуста — записи о её сбросе нет: %s", sink.String())

	store.open()
	require.NoErrorf(t, core.Drain(t.Context()), "исполненная группа отпускает Drain")
	assert.Lenf(t, store.appends(), 1, "осиротевшая группа обязана исполниться и лечь в историю")
}

type panickyStore struct {
	*fakeStore
	once sync.Once
}

func (s *panickyStore) Commit(ctx context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	s.once.Do(func() { panic("драйвер сломался") })
	return s.fakeStore.Commit(ctx, tn, drafts)
}

func TestPanickingStoreDoesNotStopLine(t *testing.T) {
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: &panickyStore{fakeStore: newFakeStore()}, Metrics: spy, Logger: sink.logger()})

	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 2, 1)), 2*time.Second,
		"паника заклинила конвейер")
	require.Errorf(t, err, "группа, на которой упал драйвер, обязана получить отказ")
	err = outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"после паники конвейер встал")
	require.NoErrorf(t, err, "следующая публикация арендатора обязана пройти")

	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishUnknown, PublishUnknown, PublishOK}, published,
		"оба сообщения партии, на фиксации которой упал драйвер, — исход unknown, следующее — ok")
	assert.Containsf(t, sink.String(), "драйвер сломался", "запись о панике несёт её значение")
	assert.Containsf(t, sink.String(), "goroutine", "запись о панике несёт стек")
}
