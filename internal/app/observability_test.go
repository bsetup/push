package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

type stubProbe struct {
	mu  sync.Mutex
	err error
}

func (p *stubProbe) Ping(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *stubProbe) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func newObservabilityHarness(t *testing.T, cfg config.Observability, p ports) (http.Handler, *stats.Metrics) {
	t.Helper()
	m := stats.NewMetrics()
	h, err := newObservability(cfg, m, p, discardLogger())
	require.NoErrorf(t, err, "служебный обработчик обязан собираться на корректной конфигурации")
	return h, m
}

func ask(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	return rec
}

func TestHealthzAnswersWhileProcessIsAliveEvenWithoutStore(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store:    &stubProbe{err: errors.New("хранилище недоступно")},
		bus:      &stubProbe{},
		presence: &stubProbe{},
	})

	rec := ask(t, h, "/healthz")

	assert.Equalf(t, http.StatusOK, rec.Code, "/healthz обязан отвечать 200 и при недоступном хранилище")
}

func TestReadyzFollowsStoreAvailability(t *testing.T) {
	store := &stubProbe{err: errors.New("хранилище недоступно")}
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store: store, bus: &stubProbe{}, presence: &stubProbe{},
	})

	down := ask(t, h, "/readyz")
	require.Equalf(t, http.StatusServiceUnavailable, down.Code, "недоступное хранилище делает узел неготовым")

	store.fail(nil)
	up := ask(t, h, "/readyz")

	assert.Equalf(t, http.StatusOK, up.Code, "восстановившееся хранилище обязано вернуть готовность")
}

func TestReadyzKeepsNodeWithBrokenBusAndPresence(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store:    &stubProbe{},
		bus:      &stubProbe{err: errors.New("шина недоступна")},
		presence: &stubProbe{err: errors.New("присутствие недоступно")},
	})

	rec := ask(t, h, "/readyz")
	require.Equalf(t, http.StatusOK, rec.Code, "узел с живым хранилищем остаётся готовым")

	body := ask(t, h, "/metrics").Body.String()
	assert.Containsf(t, body, `bsetup_push_driver_up{driver="store"} 1`, "живое хранилище обязано быть видно метрикой")
	assert.Containsf(t, body, `bsetup_push_driver_up{driver="bus"} 0`, "мёртвая шина обязана быть видна метрикой")
	assert.Containsf(
		t,
		body,
		`bsetup_push_driver_up{driver="presence"} 0`,
		"мёртвое присутствие обязано быть видно метрикой",
	)
}

// Последовательный опрос не достигнет барьера до истечения срока.
type barrierProbe struct {
	arrived *sync.WaitGroup
	all     chan struct{}
}

func newBarrier(n int) func() *barrierProbe {
	var wg sync.WaitGroup
	wg.Add(n)
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	return func() *barrierProbe { return &barrierProbe{arrived: &wg, all: all} }
}

func (p *barrierProbe) Ping(ctx context.Context) error {
	p.arrived.Done()
	select {
	case <-p.all:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestReadyzAsksPortsConcurrently(t *testing.T) {
	probe := newBarrier(3)
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store: probe(), bus: probe(), presence: probe(),
	})

	rec := ask(t, h, "/readyz")

	assert.Equalf(t, http.StatusOK, rec.Code,
		"все три порта обязаны быть опрошены одновременно: последовательный обход ждал бы первого до срока, тело: %q",
		rec.Body.String())
}

func TestBackgroundProbeAsksPortsConcurrently(t *testing.T) {
	probe := newBarrier(3)
	m := stats.NewMetrics()
	o, err := newObservability(
		config.Observability{},
		m,
		ports{store: probe(), bus: probe(), presence: probe()},
		discardLogger(),
	)
	require.NoErrorf(t, err, "служебный обработчик обязан собираться")

	o.probe(t.Context())

	body := ask(t, o, "/metrics").Body.String()
	for _, port := range []string{"store", "bus", "presence"} {
		assert.Containsf(t, body, `bsetup_push_driver_up{driver="`+port+`"} 1`,
			"порт %s обязан быть опрошен вместе с остальными", port)
	}
}

func TestFailedProbeIsCountedAsDriverError(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store:    &stubProbe{err: errors.New("хранилище недоступно")},
		bus:      &stubProbe{},
		presence: &stubProbe{},
	})

	ask(t, h, "/readyz")

	assert.Containsf(t, ask(t, h, "/metrics").Body.String(), `bsetup_push_driver_errors_total{driver="store",op="ping"} 1`,
		"неудачная проверка обязана попадать в счётчик отказов драйвера")
}

func TestPprofIsOffUnlessEnabled(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{},
	})

	rec := ask(t, h, "/debug/pprof/")

	assert.Equalf(t, http.StatusNotFound, rec.Code, "выключенный pprof обязан отсутствовать, а не отвечать отказом")
}

func TestPprofServesOnlyAllowedNetworks(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{
		PprofEnabled: true,
		PprofAllow:   []string{"10.0.0.0/8"},
	}, ports{store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{}})

	tests := []struct {
		name string
		peer string
		want int
	}{
		{name: "адрес из сети списка", peer: "10.1.2.3:40000", want: http.StatusOK},
		{name: "адрес вне сети списка", peer: "10.100.5.5:40000", want: http.StatusOK},
		{name: "чужая сеть", peer: "203.0.113.7:40000", want: http.StatusForbidden},
		{name: "та же сеть в форме IPv4-в-IPv6", peer: "[::ffff:10.1.2.3]:40000", want: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
			rq.RemoteAddr = tt.peer
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, rq)

			assert.Equalf(t, tt.want, rec.Code, "адрес %s против списка 10.0.0.0/8", tt.peer)
		})
	}
}

func TestPprofIgnoresForwardedHeaders(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{
		PprofEnabled: true,
		PprofAllow:   []string{"127.0.0.1/32"},
	}, ports{store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{}})

	rq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
	rq.RemoteAddr = "203.0.113.7:40000"
	rq.Header.Set("X-Forwarded-For", "127.0.0.1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rq)

	assert.Equalf(t, http.StatusForbidden, rec.Code,
		"подделанный X-Forwarded-For не должен открывать доступ к дампам процесса")
}

func TestPprofServesProfilesUnderPrefix(t *testing.T) {
	h, _ := newObservabilityHarness(t, config.Observability{
		PprofEnabled: true,
		PprofAllow:   []string{"192.0.2.0/24"},
	}, ports{store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{}})

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap?debug=1", "/debug/pprof/goroutine?debug=1"} {
		rq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rq.RemoteAddr = "192.0.2.10:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rq)

		assert.Equalf(t, http.StatusOK, rec.Code, "путь %s обязан обслуживаться при включённом pprof", path)
	}
}

func TestObservabilityRefusesUnparsableAllowlist(t *testing.T) {
	m := stats.NewMetrics()

	_, err := newObservability(config.Observability{
		PprofEnabled: true,
		PprofAllow:   []string{"localhost"},
	}, m, ports{store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{}}, discardLogger())

	require.Errorf(t, err, "неразбираемая сеть в списке доступа обязана валить сборку")
	assert.Containsf(t, err.Error(), "localhost", "ошибка обязана называть неразобранную запись: %v", err)
}

func TestRunServesObservabilityEndpoints(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	address := observabilityAddress(t, out)
	for path, want := range map[string]int{
		"/metrics": http.StatusOK,
		"/healthz": http.StatusOK,
		"/readyz":  http.StatusOK,
	} {
		assert.Equalf(t, want, probe(t, http.MethodGet, "http://"+address+path),
			"служебный слушатель обязан обслуживать %s", path)
	}

	cancel()
	require.NoError(t, waitDone(t, done))
}

func TestMetricsReflectRealTraffic(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].Routes = []string{config.RouteSub, config.RoutePub}

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	publish, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+address+"/bitrix/pub/?CHANNEL_ID=aa000000000000000000000000000001",
		strings.NewReader(`{"module_id":"im"}`))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")
	publish.Header.Set("Message-Expiry", "3600")
	resp, err := testClient(t).Do(publish)
	require.NoErrorf(t, err, "публикация обязана дойти до слушателя")
	require.NoError(t, resp.Body.Close())

	metricsAddress := observabilityAddress(t, out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeMetrics(t, metricsAddress), `bsetup_push_publish_total{result="ok",tenant="default"} 1`)
	}, 3*time.Second, 20*time.Millisecond, "публикация обязана быть видна в /metrics процесса")

	body := scrapeMetrics(t, metricsAddress)
	assert.Containsf(t, body, `bsetup_push_store_op_duration_seconds_count{op="commit"} 1`,
		"фиксация партии обязана попадать в гистограмму задержек хранилища")

	cancel()
	require.NoError(t, waitDone(t, done))
}

func TestRunSkipsObservabilityWhenAddressIsEmpty(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Observability.Address = ""

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	assert.Emptyf(t, logRecords(t, out.String(), "служебный слушатель поднят"),
		"без адреса служебный слушатель подниматься не должен, лог: %q", out.String())

	cancel()
	require.NoError(t, waitDone(t, done))
}

func observabilityAddress(t *testing.T, out *syncBuffer) string {
	t.Helper()
	address, _ := logRecord(t, out.String(), "служебный слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о служебном слушателе обязана нести фактический адрес")
	return address
}

func scrapeMetrics(t *testing.T, address string) string {
	t.Helper()
	rq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/metrics", nil)
	require.NoErrorf(t, err, "запрос метрик обязан собираться")
	resp, err := testClient(t).Do(rq)
	require.NoErrorf(t, err, "служебный слушатель обязан отдавать метрики")
	defer func() { require.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело метрик обязано читаться")
	return string(body)
}

func TestReadyzNamesPortsWithoutDriverErrorText(t *testing.T) {
	const secret = "redis://:пароль@127.0.0.1:6379/0"
	h, _ := newObservabilityHarness(t, config.Observability{}, ports{
		store:    &stubProbe{err: errors.New("dial " + secret)},
		bus:      &stubProbe{},
		presence: &stubProbe{},
	})

	rec := ask(t, h, "/readyz")

	assert.Containsf(t, rec.Body.String(), "store", "ответ обязан называть порт, из-за которого узел неготов")
	assert.NotContainsf(t, rec.Body.String(), secret, "текст ошибки драйвера в ответ попадать не должен")
}

func scrapeHandler(t *testing.T, m *stats.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

func TestDriverAvailabilityIsVisibleWithoutReadinessProbe(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	address := observabilityAddress(t, out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeMetrics(t, address), `bsetup_push_driver_up{driver="store"} 1`)
	}, 3*time.Second, 20*time.Millisecond,
		"доступность хранилища обязана попадать в метрики сама, без запроса /readyz")

	body := scrapeMetrics(t, address)
	assert.Containsf(t, body, `bsetup_push_driver_up{driver="bus"} 1`, "то же и для шины")
	assert.Containsf(t, body, `bsetup_push_driver_up{driver="presence"} 1`, "то же и для присутствия")

	cancel()
	require.NoError(t, waitDone(t, done))
}
