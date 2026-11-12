package transport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Access-Control-Expose-Headers: Last-Message-Id принадлежит всем ответам
// маршрута подписки (docs/compatibility.md §2.3) — и отказам, которые даёт
// обвязка запроса раньше обработчика: признак v5 (4001), арендатор
// (4025/4036), частота (4029), размер тела (413) — и обёртка мест соединений
// (4029). Раньше его ставил только обработчик подписки, и отказ обвязки
// уходил без него (СК-181). Курсора в отказах нет, и клиенту заголовок здесь
// ничего не открывает, — но контракт не делает для них исключения.
func TestSubscribeChainRefusalsCarryExposeHeaders(t *testing.T) {
	for _, tt := range []struct {
		name    string
		tune    []func(*tuning)
		spend   string
		request func(t *testing.T) *http.Request
		status  int
		text    string
	}{
		{
			name:    "4001: признак протокола v5",
			request: func(t *testing.T) *http.Request { return get(t, "/bitrix/sub/?token=v5") },
			status:  http.StatusBadRequest,
			text:    "4001: Protocol v5 is not supported.",
		},
		{
			name:    "4036: неизвестный арендатор",
			tune:    []func(*tuning){twoTenants(t)},
			request: func(t *testing.T) *http.Request { return get(t, "/bitrix/sub/?clientId=unknown-portal") },
			status:  http.StatusBadRequest,
			text:    "4036: Wrong Client Id.",
		},
		{
			name:    "4025: арендатор не определён",
			tune:    []func(*tuning){twoTenants(t)},
			request: func(t *testing.T) *http.Request { return get(t, "/bitrix/sub/") },
			status:  http.StatusBadRequest,
			text:    "4025: Client Id is required.",
		},
		{
			name:    "4029: ограничитель частоты",
			tune:    []func(*tuning){frozenRateLimit(1)},
			spend:   "/bitrix/sub/?CHANNEL_ID=broken",
			request: func(t *testing.T) *http.Request { return get(t, "/bitrix/sub/?CHANNEL_ID=broken") },
			status:  http.StatusTooManyRequests,
			text:    "4029: Too many connections",
		},
		{
			name: "413: тело сверх предела",
			tune: []func(*tuning){func(o *tuning) { o.Limits.MaxPayload = 64 }},
			request: func(t *testing.T) *http.Request {
				payload := strings.NewReader(strings.Repeat("x", 65))
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/bitrix/sub/", payload)
				r.RemoteAddr = testPeerAddr
				return r
			},
			status: http.StatusRequestEntityTooLarge,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFullHarness(t, tt.tune...)
			if tt.spend != "" {
				require.NoError(t, h.do(get(t, tt.spend)).Body.Close())
			}

			resp := h.do(tt.request(t))

			require.Equalf(t, tt.status, resp.StatusCode, "отказ обвязки отвечает своим статусом")
			assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
				"заголовок принадлежит всем ответам маршрута подписки, включая отказы обвязки")
			assert.Equalf(t, tt.text, body(t, resp), "тело — отказ обвязки, а не обработчика подписки")
		})
	}
}

// Отказ в месте соединения отвечает из обёртки мест, до обработчика подписки,
// — и тоже с заголовком маршрута.
func TestSubscribeSlotRefusalCarriesExposeHeaders(t *testing.T) {
	h := newFullHarness(t, withSlots(1, 0), longPoll)
	park(t, h, chanPrivate, "203.0.113.7")

	resp := refusedPoll(t, h, fromAddr(get(t, subscribeTarget(t, chanOther)), "198.51.100.9"))

	assertSlotRefused(t, resp)
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"заголовок принадлежит и отказу в месте соединения")
}

// Апгрейд WebSocket — не ответ long-polling: его отказ до 101 заголовка не
// несёт, как и сам 101 (docs/compatibility.md §8.1).
func TestWebSocketRefusalBeforeUpgradeHasNoExposeHeaders(t *testing.T) {
	h := newWSHarness(t)

	_, resp, err := h.dial(t, wsTarget(t, chanPrivate, "token=v5"), nil)

	require.Errorf(t, err, "апгрейд с признаком v5 не состоится")
	require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4001 отвечает статусом HTTP до 101")
	assert.Emptyf(t, resp.Header.Get("Access-Control-Expose-Headers"),
		"заголовок маршрута long-polling ответу на апгрейд не принадлежит")
}
