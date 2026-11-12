package push

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol/pb"
)

// Квота недоверенных в очереди арендатора (ADR-0054, СК-20): публикация
// браузера (/rest/, кадр WebSocket) встаёт в очередь, только пока очередь
// вместе с ней не выше половины предела — по сообщениям и по байтам; портал
// (/pub/) пользуется пределом целиком. Пользователь с подписью своего канала
// иначе забивал бы очередь, и публикации PHP получали бы отказ, которого
// портал не видит (ADR-0004).

// jsonBody — тело в size байт: JSON-строка, чтобы тело оставалось законным и
// для недоверенного источника.
func jsonBody(fill string, size int) string {
	return `"` + strings.Repeat(fill, size-2) + `"`
}

// untrustedBody — публикация браузера: публичному каналу с подписью.
func untrustedBody(t *testing.T, size int) PublishRequest {
	t.Helper()
	return request(t, Untrusted, batch(incoming(message(jsonBody("u", size), 60, publicReceiver(t, chanPublic)))))
}

// trustedBody — публикация портала приватному каналу.
func trustedBody(t *testing.T, size int) PublishRequest {
	t.Helper()
	return request(t, Trusted, batch(incoming(message(jsonBody("t", size), 60, privateReceiver(t, chanPrivate)))))
}

// queueDepth — глубина очереди конвейера арендатора, как её видит метрика.
func (m *metricsSpy) queueDepth(tenant string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queued[tenant]
}

// fillUntilRefused ставит публикации по одной за стоящим конвейером, пока
// очередь не откажет, и отдаёт ожидания принятых и сам отказ. Принятая
// публикация ждёт исполнения и не возвращается, отвергнутая возвращается
// сразу — так их и различает: по исходу либо по росту очереди.
func fillUntilRefused(
	t *testing.T,
	core *Core,
	spy *metricsSpy,
	attempts int,
	next func() PublishRequest,
) ([]<-chan error, error) {
	t.Helper()
	tenantID := testTenant(t).ID
	var accepted []<-chan error
	for range attempts {
		depth := spy.queueDepth(tenantID)
		done := runAsync(context.Background(), core, next())
		require.Eventuallyf(t, func() bool {
			return len(done) > 0 || spy.queueDepth(tenantID) > depth
		}, 5*time.Second, time.Millisecond, "публикация не встала в очередь глубиной %d и не получила отказа", depth)
		if len(done) > 0 {
			return accepted, <-done
		}
		accepted = append(accepted, done)
	}
	t.Fatalf("очередь не отказала и после %d публикаций", attempts)
	return nil, nil
}

// pairConn — соединение на паре каналов: получает и публикации портала
// (приватный), и публикации браузера (публичный).
func pairConn(t *testing.T, h *hub.Hub) *hub.Conn {
	t.Helper()
	pair := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}
	conn := h.Add(testTenant(t).ID, pair, 0)
	t.Cleanup(func() { h.Remove(conn) })
	return conn
}

// Очередь, забитая недоверенными до отказа, принимает публикацию портала и
// рассылает её — в порядке mid, следом за принятыми недоверенными. Отказ
// недоверенному — тем же путём, что у полной очереди: ErrQueueFull под
// ErrNotExecuted, исход overflow, запись в журнале.
func TestQueueFullOfUntrustedStillAdmitsAndDeliversTrusted(t *testing.T) {
	cases := []struct {
		name      string
		opts      Options
		size      int // байт тела недоверенной публикации
		trusted   int // байт тела публикации портала
		wantDepth int // глубина очереди при отказе недоверенному: половина предела
	}{
		{name: "по сообщениям", opts: Options{QueueMessages: 10}, size: 10, trusted: 10, wantDepth: 5},
		{name: "по байтам", opts: Options{QueueBytes: 1000}, size: 100, trusted: 400, wantDepth: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newGatedNext(t)
			spy := &metricsSpy{}
			sink := &logSink{}
			h := hub.New(hub.Options{})
			o := tc.opts
			o.Store, o.Metrics, o.Logger, o.Hub = store, spy, sink.logger(), h
			core := newCore(t, o)
			conn := pairConn(t, h)
			tenantID := testTenant(t).ID

			first := runAsync(context.Background(), core, untrustedBody(t, tc.size))
			<-store.held
			waits, refusal := fillUntilRefused(t, core, spy, 2*tc.wantDepth+2, func() PublishRequest {
				return untrustedBody(t, tc.size)
			})

			require.ErrorIsf(t, refusal, ErrQueueFull, "недоверенная публикация сверх половины предела обязана отвергаться")
			require.ErrorIsf(t, refusal, ErrNotExecuted, "отказ квоты — тот же отказ исполнения, что у полной очереди")
			assert.Equalf(t, tc.wantDepth, spy.queueDepth(tenantID),
				"недоверенным доступна половина предела очереди, считая исполняемую группу")
			published, _, _, _ := spy.snapshot()
			assert.Equalf(t, []string{PublishOverflow}, published, "отказ квоты считается исходом overflow")
			assert.Containsf(t, sink.String(), "публикация отвергнута до выдачи mid",
				"отказ квоты обязан оставить запись в журнале")

			trusted := runAsync(context.Background(), core, trustedBody(t, tc.trusted))
			spy.waitQueued(t, tenantID, tc.wantDepth+1)

			store.open()
			require.NoErrorf(t, outcome(t, first, 2*time.Second, "первая недоверенная не исполнилась"),
				"недоверенная публикация в пустую очередь обязана исполниться")
			for i, w := range waits {
				require.NoErrorf(t, outcome(t, w, 2*time.Second, "принятая недоверенная не исполнилась"),
					"принятая недоверенная публикация %d обязана исполниться", i)
			}
			require.NoErrorf(t, outcome(t, trusted, 2*time.Second, "публикация портала не исполнилась"),
				"публикация портала за недоверенными обязана приниматься и исполняться")

			var got []string
			for range tc.wantDepth + 1 {
				got = append(got, receive(t, conn).GetBody()[:2])
			}
			want := append(slices.Repeat([]string{`"u`}, tc.wantDepth), `"t`)
			assert.Equalf(t, want, got, "подписчик получает принятые недоверенные и следом публикацию портала, в порядке mid")
		})
	}
}

// Отказ публикации портала журнал называет и посреди потока отказов
// браузерам: ключи прореживания у источников раздельные. Иначе отказы квоты
// недоверенных закрывали бы окно, и единственный след потерянной публикации
// PHP — запись в журнале, ответ портал не разбирает (ADR-0004) — пропал бы.
func TestTrustedRefusalIsLoggedAmidUntrustedRefusals(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Metrics: spy, Logger: sink.logger(), QueueMessages: 4})

	first := runAsync(context.Background(), core, trustedBody(t, 10))
	<-store.held
	untrusted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return untrustedBody(t, 10) })
	require.ErrorIsf(t, refusal, ErrQueueFull, "недоверенная сверх половины предела обязана отвергаться")
	for i := range 3 {
		_, err := core.Publish(t.Context(), untrustedBody(t, 10))
		require.ErrorIsf(t, err, ErrQueueFull, "повторная недоверенная %d сверх квоты обязана отвергаться", i)
	}
	trusted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return trustedBody(t, 10) })
	require.ErrorIsf(t, refusal, ErrQueueFull, "публикация портала сверх предела обязана отвергаться")

	log := sink.String()
	assert.Equalf(t, 2, strings.Count(log, "публикация отвергнута до выдачи mid"),
		"отказы браузерам и отказ порталу — по записи на источник в окне, журнал: %s", log)
	assert.Containsf(t, log, "trust=недоверенный", "запись об отказе называет источник, журнал: %s", log)
	assert.Containsf(t, log, "trust=доверенный", "отказ порталу виден и после отказов браузерам, журнал: %s", log)
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, 5, countOf(published, PublishOverflow), "метрика считает каждый отказ, получено %v", published)
	assert.Lenf(t, spy.untrustedOverflows(), 4,
		"счётчик квоты недоверенных — только отказы браузерам, без отказа порталу (СК-191)")

	store.open()
	for i, w := range append(append([]<-chan error{first}, untrusted...), trusted...) {
		require.NoErrorf(t, outcome(t, w, 2*time.Second, "принятая публикация не исполнилась"),
			"принятая публикация %d обязана исполниться", i)
	}
}

// groupOfTwo — группа из двух сообщений источника trust: портала — приватному
// каналу, браузера — публичному с подписью.
func groupOfTwo(t *testing.T, trust Trust) PublishRequest {
	t.Helper()
	receiver := func() *pb.Receiver { return privateReceiver(t, chanPrivate) }
	if trust == Untrusted {
		receiver = func() *pb.Receiver { return publicReceiver(t, chanPublic) }
	}
	return request(t, trust, batch(incoming(
		message(jsonBody("m", 10), 60, receiver()),
		message(jsonBody("m", 10), 60, receiver()),
	)))
}

// Отказ квоты недоверенных считают две серии: publish_total{overflow} — как
// всякий отказ до выдачи mid, и свой счётчик — только его, по сообщению
// группы (СК-191). Отказ порталу при полной очереди свой счётчик не трогает:
// по нему эксплуатант отличает «браузеры упёрлись в свою половину» от
// «очередь арендатора забита целиком», а панели по overflow видят оба.
func TestUntrustedQuotaRefusalIsCountedApartFromFullQueue(t *testing.T) {
	cases := []struct {
		name      string
		trust     Trust
		untrusted int // отказов квоты недоверенных: по сообщению отвергнутой группы
	}{
		{name: "квота недоверенных", trust: Untrusted, untrusted: 2},
		{name: "полная очередь у портала", trust: Trusted, untrusted: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newGatedNext(t)
			spy := &metricsSpy{}
			core := newCore(t, Options{Store: store, Metrics: spy, QueueMessages: 4})
			tenantID := testTenant(t).ID

			first := runAsync(context.Background(), core, trustedBody(t, 10))
			<-store.held
			accepted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return groupOfTwo(t, tc.trust) })
			require.ErrorIsf(t, refusal, ErrQueueFull, "группа %s сверх доступного ей предела обязана отвергаться", tc.trust)

			published, _, _, _ := spy.snapshot()
			assert.Equalf(t, 2, countOf(published, PublishOverflow),
				"publish_total{overflow} считает каждое сообщение отвергнутой группы любого источника, получено %v", published)
			got := spy.untrustedOverflows()
			assert.Equalf(t, tc.untrusted, countOf(got, tenantID),
				"счётчик квоты недоверенных под арендатором %q, получено %v", tenantID, got)
			assert.Lenf(t, got, tc.untrusted, "счётчик квоты недоверенных — только отказы квоты, получено %v", got)

			store.open()
			for i, w := range append([]<-chan error{first}, accepted...) {
				require.NoErrorf(t, outcome(t, w, 2*time.Second, "принятая публикация не исполнилась"),
					"принятая публикация %d обязана исполниться", i)
			}
		})
	}
}

// Издатели обоих классов наперегонки за стоящим конвейером, и недоверенных
// вдесятеро больше: без квоты они заняли бы очередь почти целиком. С квотой
// их принято не больше половины предела за вычетом первой группы портала,
// публикации портала не отвергнуты ни одна, и всё принятое исполняется
// (гонки — под -race, NFR-02).
func TestConcurrentPublishersOfBothClassesKeepUntrustedWithinQuota(t *testing.T) {
	const (
		limit     = 40
		untrusted = 100
		trusted   = 10
		// Первая группа — портала и уже стоит в очереди: недоверенной
		// остаётся половина предела без неё.
		quota = limit/2 - 1
	)
	store := newGatedNext(t)
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Metrics: spy, QueueMessages: limit})
	tenantID := testTenant(t).ID

	first := runAsync(context.Background(), core, trustedBody(t, 10))
	<-store.held

	type result struct {
		trust Trust
		err   error
	}
	results := make(chan result, untrusted+trusted)
	publish := func(req PublishRequest) {
		go func() {
			_, err := core.Publish(context.Background(), req)
			results <- result{trust: req.Trust, err: err}
		}()
	}
	for i := range untrusted {
		publish(untrustedBody(t, 10))
		if i%(untrusted/trusted) == 0 {
			publish(trustedBody(t, 10))
		}
	}

	// Принятые ждут исполнения и не возвращаются, пока конвейер стоит:
	// каждая публикация либо вернула отказ, либо стоит в очереди за первой.
	refused := map[Trust]int{}
	settled := func() int { return refused[Untrusted] + refused[Trusted] + spy.queueDepth(tenantID) - 1 }
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	deadline := time.After(5 * time.Second)
	for settled() < untrusted+trusted {
		select {
		case r := <-results:
			require.ErrorIsf(t, r.err, ErrQueueFull, "за стоящим конвейером %s публикация может только отвергнуться", r.trust)
			refused[r.trust]++
		case <-tick.C:
		case <-deadline:
			t.Fatalf("за пять секунд разошлись %d публикаций из %d", settled(), untrusted+trusted)
		}
	}
	accepted := untrusted - refused[Untrusted]
	assert.LessOrEqualf(
		t,
		accepted,
		quota,
		"недоверенным принято не больше половины предела за вычетом первой группы, отвергнуто %d из %d",
		refused[Untrusted],
		untrusted,
	)
	assert.Zerof(
		t,
		refused[Trusted],
		"публикациям портала место остаётся всегда: отвергнуто %d из %d",
		refused[Trusted],
		trusted,
	)

	store.open()
	require.NoErrorf(t, outcome(t, first, 2*time.Second, "первая публикация не исполнилась"),
		"первая публикация обязана исполниться")
	for range accepted + trusted - refused[Trusted] {
		select {
		case r := <-results:
			require.NoErrorf(t, r.err, "принятая %s публикация обязана исполниться", r.trust)
		case <-time.After(2 * time.Second):
			t.Fatalf("принятые публикации не исполнились за две секунды")
		}
	}
}
