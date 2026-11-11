package transport

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/protocol"
)

// Отказ ограничителя частоты виден эксплуатанту (СК-182): метрика
// bsetup_push_rate_limited_total{class} — каждый отказ, журнал — warn одной
// записью на окно по арендатору и классу маршрута. Раньше на маршрутах
// браузера отказ оставлял только debug-запись общей точки отображения, и
// включивший rate_limit_* не узнавал, срабатывает ли порог.

const rateLimitedMsg = "запрос отклонён ограничителем частоты"

// rateRefused — запрос подписки, которому корзина уже не даёт токена.
func rateRefused(t *testing.T, h *harness) {
	t.Helper()
	resp := h.do(get(t, "/bitrix/sub/?CHANNEL_ID=broken"))
	require.Equalf(t, http.StatusTooManyRequests, resp.StatusCode, "корзина пуста — 4029 → HTTP 429")
	require.NoError(t, resp.Body.Close())
}

// Поток отказов маршрута браузера — одна запись на окно, метрика — каждый.
func TestRateLimitRefusalsAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, frozenRateLimit(1), withMetrics(spy))
	clk := withClock(h)
	require.Truef(t, admitted(t, h, "203.0.113.7"), "первый запрос выбирает корзину")

	const refusals = 20
	for range refusals {
		rateRefused(t, h)
	}

	require.Lenf(t, spy.rateLimits(), refusals, "метрика обязана считать каждый отказ")
	assert.Equalf(t, "sub", spy.rateLimits()[0], "метка — класс маршрута")
	rec, ok := h.logs.find(rateLimitedMsg)
	require.Truef(t, ok, "отказ обязан оставить запись warn, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись видна на уровне журнала по умолчанию")
	assert.Equalf(t, "sub", rec["route"], "запись называет маршрут")
	assert.Equalf(t, "sub", rec["class"], "запись называет класс порогов")
	assert.Equalf(t, "default", rec["tenant"], "запись называет арендатора")
	assert.Equalf(t, "203.0.113.7", rec["client"], "запись называет адрес клиента")
	assertThinned(t, h, rateLimitedMsg, refusals, func() {
		clk.advance(logrepeat.DefaultWindow)
		rateRefused(t, h)
	})
}

// Отказ публикации портала пишет и считает publicationRefused — с кодом и
// своим счётчиком; запись ограничителя его не дублирует, а метрика
// ограничителя считает и его.
func TestRateLimitedPortalPublicationIsLoggedOnce(t *testing.T) {
	spy := &metricsSpy{}
	at := time.Unix(1785874935, 0)
	h := newFullHarness(t, withMetrics(spy), func(o *tuning) {
		o.Limits.RateLimitEnabled = true
		o.Limits.RateLimitPubRPS = 1
		o.Limits.RateLimitPubBurst = 1
		o.Now = func() time.Time { return at }
	})
	for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		resp := h.do(post(t, publishTarget(chanPrivate), `{"n":1}`))
		require.Equalf(t, want, resp.StatusCode, "корзина публикаций — один запрос")
		require.NoError(t, resp.Body.Close())
	}

	assert.Equalf(t, []string{"pub"}, spy.rateLimits(), "метрика ограничителя считает отказ публикации классом pub")
	assert.Equalf(t, []refusal{{"default", int(protocol.CodeTooManyConnections)}}, spy.publicationRefusals(),
		"отказ публикации портала считает и счётчик отвергнутых публикаций")
	assert.Equalf(t, 1, h.logs.count("публикация доверенного маршрута отвергнута"),
		"отказ публикации пишет своя запись, лог: %v", h.logs.all())
	assert.Zerof(t, h.logs.count(rateLimitedMsg), "второй записи об одном отказе нет, лог: %v", h.logs.all())
}

// Кадр команды WebSocket сверх корзины закрывает соединение (ADR-0058) мимо
// обвязки запроса — и считается и пишется так же.
func TestRateLimitedWebSocketFrameIsCountedAndLogged(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, frozenRateLimit(1), withMetrics(spy))
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, ownStats(t))
	expectClose(t, c, protocol.CodeTooManyConnections)

	assert.Equalf(t, []string{"sub"}, spy.rateLimits(), "метрика считает отказ кадра классом sub")
	rec, ok := h.logs.find(rateLimitedMsg)
	require.Truef(t, ok, "отказ кадра обязан оставить запись warn, лог: %v", h.logs.all())
	assert.Equalf(t, specWS.name, rec["route"], "запись называет транспорт кадра")
}
