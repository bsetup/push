package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

func status(t *testing.T, resp *http.Response) int {
	t.Helper()
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestListenerServesOnlyItsOwnRoutes(t *testing.T) {
	type probe struct{ path, method string }
	sub := []probe{{"/bitrix/sub/", http.MethodGet}, {"/bitrix/subws/", http.MethodGet}}
	rest := []probe{
		{"/bitrix/pub/", http.MethodGet},
		{"/bitrix/rest/", http.MethodPost},
	}

	tests := []struct {
		name   string
		routes []string
		served []probe
		absent []probe
	}{
		{name: "только подписка", routes: []string{config.RouteSub}, served: sub, absent: rest},
		{
			name:   "публикация и rest",
			routes: []string{config.RoutePub, config.RouteRest},
			served: rest,
			absent: sub,
		},
	}

	do := func(t *testing.T, h *harness, p probe) int {
		t.Helper()
		r := get(t, p.path)
		r.Method = p.method
		return status(t, h.do(r))
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.routes)

			for _, p := range tt.served {
				assert.NotEqualf(t, http.StatusNotFound, do(t, h, p),
					"маршрут %s включён на слушателе и обязан обслуживаться", p.path)
			}
			for _, p := range tt.absent {
				assert.Equalf(t, http.StatusNotFound, do(t, h, p),
					"маршрут %s на этом слушателе не включён и обязан отвечать 404", p.path)
			}
		})
	}
}

func TestRoutesMatchMethodTogetherWithPath(t *testing.T) {
	h := newFullHarness(t)

	tests := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/bitrix/sub/", "обслуживается"},
		{http.MethodOptions, "/bitrix/sub/", "обслуживается"},
		{http.MethodPost, "/bitrix/sub/", "404"},
		{http.MethodDelete, "/bitrix/sub/", "404"},
		{http.MethodGet, "/bitrix/subws/", "обслуживается"},
		{http.MethodPost, "/bitrix/subws/", "404"},
		{http.MethodPost, "/bitrix/pub/", "обслуживается"},
		{http.MethodGet, "/bitrix/pub/", "обслуживается"},
		{http.MethodOptions, "/bitrix/pub/", "404"},
		{http.MethodPost, "/bitrix/rest/", "обслуживается"},
		{http.MethodGet, "/bitrix/rest/", "404"},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			r := get(t, tt.path)
			r.Method = tt.method

			code := status(t, h.do(r))
			if tt.want == "404" {
				assert.Equalf(t, http.StatusNotFound, code,
					"%s %s не совпадает ни с одним маршрутом: метод — часть ключа роутера", tt.method, tt.path)
				return
			}
			assert.NotEqualf(t, http.StatusNotFound, code, "%s %s обязан обслуживаться", tt.method, tt.path)
		})
	}
}

func TestNotFoundCarriesPlainTextAndCORS(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/foreign/path"))

	assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "незарегистрированный путь даёт 404")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "404 отдаётся text/plain")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит и на 404")
	assert.Emptyf(t, body(t, resp), "тело 404 пустое")
}

func TestServerStatIsNotRouted(t *testing.T) {
	h := newFullHarness(t)

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			r := get(t, "/server-stat/")
			r.Method = method

			resp := h.do(r)

			assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "%s /server-stat/ обязан отвечать 404 роутера", method)
			assert.Emptyf(t, body(t, resp), "тело 404 пустое")
		})
	}
}

func TestHTTPRoutesMatchByPrefix(t *testing.T) {
	h := newFullHarness(t)

	for _, path := range []string{
		"/bitrix/sub/?CHANNEL_ID=" + channelID(t, chanPrivate),
		"/bitrix/sub/extra-suffix",
		"/bitrix/subws/extra-suffix",
		"/bitrix/pub/?x=1",
	} {
		t.Run(path, func(t *testing.T) {
			assert.NotEqualf(t, http.StatusNotFound, status(t, h.do(get(t, path))),
				"префиксное сопоставление обязано принимать %s", path)
		})
	}
}

func TestRoutePrefixIncludesQuery(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Paths.Pub = "/bitrix/pub/?CHANNEL_ID=" })

	served := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate))
	assert.Equalf(t, http.StatusOK, status(t, served), "query начинается с префикса маршрута — маршрут совпал")

	other := h.do(get(t, "/bitrix/pub/?x=1&CHANNEL_ID="+chanPrivate))
	assert.Equalf(t, http.StatusNotFound, status(t, other), "query начинается иначе — маршрут не совпал")
}

func TestPlainGetOnUpgradePathIsServedByPolling(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/subws/?CHANNEL_ID="+channelID(t, chanPrivate)))

	assert.Equalf(t, http.StatusNotModified, status(t, resp),
		"GET без заголовков апгрейда обязан достаться long-polling'у")
}

func TestWebSocketEntryRequiresUpgradeHeaders(t *testing.T) {
	h := newFullHarness(t)
	r := get(t, "/bitrix/subws/?CHANNEL_ID="+channelID(t, chanPrivate))
	r.Header.Set("Upgrade", "websocket")

	assert.Equalf(t, http.StatusNotModified, status(t, h.do(r)),
		"одного заголовка Upgrade для записи апгрейда недостаточно")
}

func TestFirstRegisteredPrefixWins(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Paths.Sub = "/bitrix/"
		o.Paths.SubWS = "/bitrix/subws/"
	})

	resp := h.do(get(t, "/bitrix/pub/"))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode,
		"путь обязан достаться первому зарегистрированному маршруту")
	assert.Equalf(t, "4010: Wrong Channel Id.", body(t, resp),
		"обслуживает подписка: она отвечает 4010 на запрос без CHANNEL_ID")
}

func TestHandlerRejectsUnknownRouteName(t *testing.T) {
	h := newFullHarness(t)

	_, err := h.server.Handler([]string{config.RouteSub, "неизвестный"})

	require.Errorf(t, err, "неизвестное имя маршрута обязано валить сборку слушателя")
	assert.Containsf(t, err.Error(), "неизвестный", "ошибка обязана называть маршрут: %v", err)
}

func TestNewRejectsUnparsableTrustedProxies(t *testing.T) {
	_, err := New(Options{
		Core: newFullHarness(t).core, Tenants: testTenants(t, testLimits()),
		Paths: testPaths(), TrustedProxies: []string{"10.0.0.1"},
	})

	require.Errorf(t, err, "запись без длины префикса не является CIDR")
	assert.Containsf(t, err.Error(), "10.0.0.1", "ошибка обязана называть запись: %v", err)
}

func TestNewRequiresCoreAndTenants(t *testing.T) {
	core := newFullHarness(t).core

	_, err := New(Options{Tenants: testTenants(t, testLimits()), Paths: testPaths()})
	require.Errorf(t, err, "транспорт без ядра собираться не должен")
	assert.Containsf(t, err.Error(), "ядра", "ошибка обязана называть недостающую зависимость: %v", err)

	_, err = New(Options{Core: core, Paths: testPaths()})
	require.Errorf(t, err, "транспорт без реестра арендаторов собираться не должен")
	assert.Containsf(t, err.Error(), "арендатор", "ошибка обязана называть недостающую зависимость: %v", err)
}
