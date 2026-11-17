package transport

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// metricsSpy — метрики глазами транспорта. Своя реализация, а не
// internal/stats: транспорту важно, о чём он сообщает, а как метрика устроена
// внутри — проверяется там, где она живёт.
type metricsSpy struct {
	mu         sync.Mutex
	opened     []string
	closed     []string
	tenants    []int
	v5         int
	target     int
	websocket  []string
	unparsable []string
	refused    []refusal
	input      []string
	pongs      int
	slots      []string
	rate       []string
	prefixes   int
	auth       []authRefusal
}

func (m *metricsSpy) TenantPrefixUnknown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prefixes++
}

// unknownPrefixes — сколько запросов пришло с неизвестным префиксом пути при
// остатке-маршруте (ADR-0078).
func (m *metricsSpy) unknownPrefixes() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prefixes
}

func (m *metricsSpy) RateLimited(class string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rate = append(m.rate, class)
}

// rateLimits — отказы ограничителя частоты по классам маршрута, в порядке
// событий.
func (m *metricsSpy) rateLimits() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.rate...)
}

func (m *metricsSpy) ConnectionRefused(limit string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slots = append(m.slots, limit)
}

// connectionRefusals — отказы в месте соединения по пределам, в порядке
// событий (ADR-0056).
func (m *metricsSpy) connectionRefusals() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.slots...)
}

func (m *metricsSpy) PongSkipped() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pongs++
}

// pongsSkipped — сколько pong не продлили метки присутствия (ADR-0055).
func (m *metricsSpy) pongsSkipped() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pongs
}

func (m *metricsSpy) ClientInputRejected(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.input = append(m.input, reason)
}

// inputRejections — сколько раз вход клиента отвергнут по причине reason.
func (m *metricsSpy) inputRejections(reason string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.input {
		if r == reason {
			n++
		}
	}
	return n
}

// refusal — отказ доверенной публикации глазами метрики.
type refusal struct {
	tenant string
	code   int
}

func (m *metricsSpy) PublicationRefused(tenant string, code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refused = append(m.refused, refusal{tenant, code})
}

func (m *metricsSpy) publicationRefusals() []refusal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]refusal(nil), m.refused...)
}

func (m *metricsSpy) ConnectionOpened(transport string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opened = append(m.opened, transport)
}

func (m *metricsSpy) ConnectionClosed(transport string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = append(m.closed, transport)
}

func (m *metricsSpy) TenantRejected(code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tenants = append(m.tenants, code)
}

func (m *metricsSpy) ProtocolV5Rejected() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.v5++
}

func (m *metricsSpy) TargetRejected() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.target++
}

func (m *metricsSpy) WebSocketFailed(op string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.websocket = append(m.websocket, op)
}

func (m *metricsSpy) RequestUnparsable(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unparsable = append(m.unparsable, reason)
}

func (m *metricsSpy) unparsableReasons() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.unparsable...)
}

func (m *metricsSpy) connections() (opened, closed []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.opened...), append([]string(nil), m.closed...)
}

func (m *metricsSpy) rejections() (tenants []int, v5 int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.tenants...), m.v5
}

func (m *metricsSpy) websocketFailures() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.websocket...)
}

func withMetrics(spy *metricsSpy) func(*tuning) {
	return func(o *tuning) { o.Metrics = spy }
}

// Соединения различаются по транспорту: резкое падение одного графика при
// целом втором — это обрыв на стороне nginx, а не общий сбой (NFR-16).
func TestConnectionsAreReportedByTransport(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
	require.NoError(t, resp.Body.Close())

	opened, closed := spy.connections()
	assert.Equalf(t, []string{TransportPolling}, opened, "опрос обязан считаться соединением транспорта longpoll")
	assert.Equalf(t, []string{TransportPolling}, closed, "завершённый опрос обязан сниматься с учёта")
}

// Отказ резолюции арендатора считается по коду: 4025 и 4036 означают разное —
// portal не прислал clientId и portal прислал неизвестный (FR-45).
func TestTenantRejectionsAreCountedByCode(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, twoTenants(t), withMetrics(spy))

	unknown := h.do(get(t, "/bitrix/sub/?clientId=unknown-portal"))
	require.NoError(t, unknown.Body.Close())
	missing := h.do(get(t, "/bitrix/sub/"))
	require.NoError(t, missing.Body.Close())

	rejected, _ := spy.rejections()
	assert.Equalf(t, []int{4036, 4025}, rejected,
		"оба отказа резолюции обязаны считаться под своими кодами, получено %v", rejected)
}

// Запрос с признаками протокола v5 отвергается и считается: рост этого счётчика
// означает устаревший модуль pull на портале, а не атаку (ADR-0011).
func TestProtocolV5RejectionIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(get(t, "/bitrix/sub/?jsonRpc=true"))
	require.NoError(t, resp.Body.Close())

	_, v5 := spy.rejections()
	assert.Equalf(t, 1, v5, "отклонённый запрос протокола v5 обязан попадать в счётчик")
}

// Обычный запрос арендатора и протокола v5 не касается: счётчики обязаны
// молчать, пока нечего считать.
func TestServedRequestCountsNoRejection(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
	require.NoError(t, resp.Body.Close())

	rejected, v5 := spy.rejections()
	assert.Emptyf(t, rejected, "обслуженный запрос в отказы арендатора попадать не должен")
	assert.Zerof(t, v5, "обслуженный запрос в отказы протокола v5 попадать не должен")
}

// Несостоявшийся апгрейд виден счётчиком, а не только записью в логе. Счётчик
// нужен потому, что на этой стадии клиенту ответила библиотека, а маршрут ошибку
// наверх не отдаёт вовсе (NFR-13, NFR-16). Всё, что отверг бы ws, отвергает
// сторож рукопожатия раньше библиотеки, а версию 8 и HTTP/1.0
// библиотека принимает, — отказать ей остаётся в перехвате
// соединения: ответ, который перехватить нельзя.
func TestFailedWebSocketUpgradeIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	rq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, wsTarget(t, chanPrivate), nil)
	rq.Header.Set("Connection", "Upgrade")
	rq.Header.Set("Upgrade", "websocket")
	rq.Header.Set("Sec-WebSocket-Version", "13")
	rq.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	rec := httptest.NewRecorder()

	// Статус 101 библиотека успевает записать до перехвата — несостоявшийся
	// апгрейд виден только по отказу перехвата.
	h.handler.ServeHTTP(rec, rq)

	assert.Equalf(t, []string{wsOpUpgrade}, spy.websocketFailures(),
		"отказ апгрейда обязан попадать в счётчик отказов WebSocket")
}

// Живое WebSocket-соединение считается тем же счётчиком, что и опрос, но под
// своим транспортом — и снимается с учёта на закрытии.
func TestWebSocketConnectionIsReportedByTransport(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy))

	c := h.mustDial(t, wsTarget(t, chanPrivate))
	require.Eventuallyf(t, func() bool {
		opened, _ := spy.connections()
		return len(opened) == 1
	}, wsWait, time.Millisecond, "установленное соединение обязано попадать в метрику живых")

	require.NoError(t, c.CloseNow())
	require.Eventuallyf(t, func() bool {
		_, closed := spy.connections()
		return len(closed) == 1
	}, wsWait, time.Millisecond, "закрытое соединение обязано сниматься с учёта")

	opened, closed := spy.connections()
	assert.Equalf(t, []string{TransportWebSocket}, opened, "транспорт соединения — websocket")
	assert.Equalf(t, []string{TransportWebSocket}, closed, "транспорт закрытого соединения — тот же")
}
