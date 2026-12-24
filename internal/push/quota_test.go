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
)

func jsonBody(fill string, size int) string {
	return `"` + strings.Repeat(fill, size-2) + `"`
}

func untrustedBody(t *testing.T, size int) PublishRequest {
	t.Helper()
	return request(t, Untrusted, batch(incoming(message(jsonBody("u", size), 60, publicReceiver(t, chanPublic)))))
}

func trustedBody(t *testing.T, size int) PublishRequest {
	t.Helper()
	return request(t, Trusted, batch(incoming(message(jsonBody("t", size), 60, privateReceiver(t, chanPrivate)))))
}

func (m *metricsSpy) queueDepth(tenant string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queued[tenant]
}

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

func pairConn(t *testing.T, h *hub.Hub) *hub.Conn {
	t.Helper()
	pair := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}
	conn := h.Add(testTenant(t).ID, pair, 0)
	t.Cleanup(func() { h.Remove(conn) })
	return conn
}

func TestQueueFullOfUntrustedStillAdmitsAndDeliversTrusted(t *testing.T) {
	cases := []struct {
		name      string
		opts      Options
		size      int
		trusted   int
		wantDepth int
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

func TestConcurrentPublishersOfBothClassesKeepUntrustedWithinQuota(t *testing.T) {
	const (
		limit     = 40
		untrusted = 100
		trusted   = 10
		// Первую группу портала учитывает общая половина очереди.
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

	// Принятые публикации не возвращаются до освобождения конвейера.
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
