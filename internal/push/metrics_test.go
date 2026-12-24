package push

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol/pb"
)

// metricsSpy — метрики глазами ядра. Значения задержек не проверяются: часы
// теста ничего о них не знают, а вот сам факт замера — инвариант (NFR-16).
type metricsSpy struct {
	mu        sync.Mutex
	published []string
	tenants   []string
	delivered []int
	storeOps  []string
	failures  []string
	queued    map[string]int
	busQueued map[string][]int
	truncated []string
	untrusted []string
	dups      int
	gaps      int
	retries   int
	unsent    map[string]int
}

func (m *metricsSpy) BusRetried() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries++
}

func (m *metricsSpy) BusUnsent(reason string, envelopes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unsent == nil {
		m.unsent = map[string]int{}
	}
	m.unsent[reason] += envelopes
}

// courierEvents — сколько повторов отказавших пачек сделал отправитель в шину
// и сколько конвертов не отправлено, по причине (courier_retry.go).
func (m *metricsSpy) courierEvents() (retries int, unsent map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.retries, maps.Clone(m.unsent)
}

func (m *metricsSpy) BusDuplicate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dups++
}

func (m *metricsSpy) BusSequenceGap() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gaps++
}

// sequenceEvents — сколько конвертов шины отброшено повтором и сколько
// разрывов номеров увидел приём (sequence.go).
func (m *metricsSpy) sequenceEvents() (duplicates, gaps int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dups, m.gaps
}

func (m *metricsSpy) UntrustedOverflow(tenant string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.untrusted = append(m.untrusted, tenant)
}

// untrustedOverflows — арендаторы отказов квоты недоверенных, по сообщению.
func (m *metricsSpy) untrustedOverflows() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.untrusted...)
}

func (m *metricsSpy) CatchUpTruncated(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.truncated = append(m.truncated, reason)
}

// truncations — причины обрезок и отказов докачки по порядку.
func (m *metricsSpy) truncations() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.truncated...)
}

func (m *metricsSpy) BusQueue(tenant string, envelopes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busQueued == nil {
		m.busQueued = map[string][]int{}
	}
	m.busQueued[tenant] = append(m.busQueued[tenant], envelopes)
}

// busQueueDepths — значения глубины очереди шины арендатора по порядку.
func (m *metricsSpy) busQueueDepths(tenant string) []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.busQueued[tenant]...)
}

func (m *metricsSpy) PublishQueue(tenant string, messages int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queued == nil {
		m.queued = map[string]int{}
	}
	m.queued[tenant] = messages
}

// waitQueued дожидается, пока очередь конвейера арендатора, как её видит
// метрика, станет равна want.
func (m *metricsSpy) waitQueued(t *testing.T, tenant string, want int) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.queued[tenant] == want
	}, 5*time.Second, time.Millisecond, "очередь конвейера арендатора %q обязана дойти до %d сообщений", tenant, want)
}

func (m *metricsSpy) Published(tenant, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.published = append(m.published, result)
	m.tenants = append(m.tenants, tenant)
}

func (m *metricsSpy) Delivered(tenant string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delivered = append(m.delivered, n)
	m.tenants = append(m.tenants, tenant)
}

// publishTenants — арендаторы, под которыми считались публикации и доставки.
func (m *metricsSpy) publishTenants() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.tenants...)
}

func (m *metricsSpy) StoreOp(op string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeOps = append(m.storeOps, op)
}

func (m *metricsSpy) DriverFailed(driver, op string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures = append(m.failures, driver+"/"+op)
}

func (m *metricsSpy) snapshot() ([]string, []int, []string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.published...), append([]int(nil), m.delivered...),
		append([]string(nil), m.storeOps...), append([]string(nil), m.failures...)
}

// Публикация считается по исходу, а доставки — по числу соединений, до которых
// сообщение дошло: одно сообщение уходит стольким, сколько висит на его каналах.
func TestSuccessfulPublishIsCountedWithItsDeliveries(t *testing.T) {
	spy := &metricsSpy{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h, Metrics: spy})
	subscription := []channel.Ref{ref(t, chanPrivate)}
	h.Add(testTenant(t).ID, subscription, 0)
	h.Add(testTenant(t).ID, subscription, 0)

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	published, delivered, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishOK}, published, "успешная публикация считается ровно один раз")
	assert.Equalf(t, []int{2}, delivered, "доставки считаются по числу соединений, получивших сообщение")
	assert.Equalf(t, []string{testTenant(t).ID, testTenant(t).ID}, spy.publishTenants(),
		"публикация и доставки считаются под арендатором: разбивку по порталам даёт только метрика")
}

// Отказ фиксации — отказ, который публикация возвращает вызывающему коду:
// считается и как потерянная публикация, и как отказ драйвера
// (site/content/docs/architecture/delivery.md §7.1, NFR-13).
func TestPublishWithoutMessageIDIsCountedAsFailure(t *testing.T) {
	spy := &metricsSpy{}
	store := newFakeStore()
	store.commitErr = errors.New("хранилище недоступно")
	core := newCore(t, Options{Store: store, Metrics: spy})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.Errorf(t, err, "без mid сообщение бесполезно клиенту — публикация обязана отказать")

	published, _, _, failures := spy.snapshot()
	assert.Equalf(t, []string{PublishError}, published, "неудачная публикация обязана попасть в счётчик отказом")
	assert.Containsf(
		t,
		failures,
		"store/commit",
		"отказ фиксации обязан считаться отказом драйвера, получено %v",
		failures,
	)
}

// Неизвестный исход фиксации — и отказ драйвера, и публикация с исходом
// unknown, а не error: партия могла и записаться, и журнал не утверждает
// того, чего ядро не знает (ADR-0040).
func TestUncertainCommitIsCountedAsUnknownPublication(t *testing.T) {
	spy := &metricsSpy{}
	store := newFakeStore()
	store.commitErr = fmt.Errorf("%w: обрыв связи на COMMIT", ErrUncertain)
	core := newCore(t, Options{Store: store, Metrics: spy})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.ErrorIsf(t, err, ErrUncertain, "ожидающий узнаёт, что исход неизвестен")

	published, _, _, failures := spy.snapshot()
	assert.Equalf(t, []string{PublishUnknown}, published, "сообщение с неизвестным исходом фиксации — unknown")
	assert.Containsf(t, failures, "store/commit", "неизвестный исход — отказ драйвера, получено %v", failures)
}

// Задержки хранилища замеряются на каждой операции порта: без commit не
// увидеть деградацию публикации, без since и last_id — деградацию докачки.
func TestStoreOperationsAreTimed(t *testing.T) {
	spy := &metricsSpy{}
	store := newFakeStore()
	core := newCore(t, Options{Store: store, Metrics: spy})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	_, err = core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}, Cursor: cursor(t),
	})
	require.NoErrorf(t, err, "подписка с курсором обязана пройти")

	_, err = core.LastID(t.Context(), testTenant(t), []channel.Ref{ref(t, chanPrivate)})
	require.NoErrorf(t, err, "чтение последнего идентификатора обязано пройти")

	_, _, ops, _ := spy.snapshot()
	for _, want := range []string{"commit", "since", "last_id"} {
		assert.Containsf(t, ops, want, "операция %q обязана попадать в гистограмму задержек, получено %v", want, ops)
	}
}

// Отказ шины задерживает межинстансную доставку, локальная при этом
// состоялась (site/content/docs/architecture/failures.md §9), — и молчать об отказе нельзя (NFR-13).
func TestBusFailureIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	bus := newOutageBus()
	core := newCore(t, Options{Bus: bus, Metrics: spy, BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "отказ шины не меняет ответ издателю")
	bus.awaitAttempts(t, 2, "отказавшая пачка обязана повторяться")
	bus.down.Store(false)
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	_, _, _, failures := spy.snapshot()
	assert.Containsf(t, failures, "bus/publish", "отказ публикации на шину обязан считаться, получено %v", failures)
	retries, _ := spy.courierEvents()
	assert.Positivef(t, retries, "повтор отказавшей пачки обязан считаться")
}

// Отказы присутствия подписку и ответ не валят, поэтому единственным следом
// был бы журнал: счётчик — второй след (NFR-13).
func TestPresenceFailuresAreCounted(t *testing.T) {
	spy := &metricsSpy{}
	presence := newFakePresence()
	presence.err = errors.New("присутствие недоступно")
	core := newCore(t, Options{Presence: presence, Metrics: spy})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)},
	})
	require.NoErrorf(t, err, "недоступное присутствие подписку не валит")

	_, err = core.Publish(t.Context(), request(t, Trusted, batch(channelStats(privateChannelID(t, chanPrivate)))))
	require.NoErrorf(t, err, "недоступное присутствие ответ channelStats не валит")

	_, _, _, failures := spy.snapshot()
	assert.Containsf(t, failures, "presence/touch", "отказ метки присутствия обязан считаться, получено %v", failures)
	assert.Containsf(t, failures, "presence/online", "отказ чтения присутствия обязан считаться, получено %v", failures)
}

// Доставка с шины считается наравне с локальной публикацией: подписчику всё
// равно, на каком инстансе опубликовали сообщение, которое он получил.
func TestDeliveriesFromBusAreCounted(t *testing.T) {
	spy := &metricsSpy{}
	bus := newFakeBus()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Bus: bus, Hub: h, Metrics: spy})
	h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- core.Consume(ctx) }()

	bus.stream <- Envelope{
		Origin:  "чужой процесс",
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: &pb.OutgoingMessage{Body: "с соседнего инстанса"},
	}

	require.Eventuallyf(t, func() bool {
		_, delivered, _, _ := spy.snapshot()
		return len(delivered) > 0
	}, 2*time.Second, time.Millisecond, "доставка с шины обязана попадать в счётчик")

	stop()
	require.NoErrorf(t, <-done, "приём с шины завершается по отмене контекста штатно")

	_, delivered, _, _ := spy.snapshot()
	assert.Equalf(t, []int{1}, delivered, "конверт с шины доставлен одному соединению")
}
