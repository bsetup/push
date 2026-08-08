package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// upgrade — запрос апгрейда WebSocket. Заголовок Connection у браузеров
// приходит списком («keep-alive, Upgrade» у Firefox), поэтому список и здесь.
func upgrade(t *testing.T, target string) *http.Request {
	t.Helper()
	r := get(t, target)
	r.Header.Set("Connection", "keep-alive, Upgrade")
	r.Header.Set("Upgrade", "websocket")
	return r
}

// status возвращает статус ответа, закрывая тело.
func status(t *testing.T, resp *http.Response) int {
	t.Helper()
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// Слушатель поднимает ровно свой набор маршрутов: чужие пути на нём не
// обслуживаются вовсе (FR-46). Это тот же признак, по которому пресет
// bitrix-env разносит подписку и публикацию по разным портам.
func TestListenerServesOnlyItsOwnRoutes(t *testing.T) {
	type probe struct{ path, method string }
	sub := []probe{{"/bitrix/sub/", http.MethodGet}, {"/bitrix/subws/", http.MethodGet}}
	rest := []probe{{"/bitrix/pub/", http.MethodGet}, {"/bitrix/rest/", http.MethodPost}, {"/server-stat/", http.MethodGet}}

	tests := []struct {
		name   string
		routes []string
		served []probe
		absent []probe
	}{
		{name: "только подписка", routes: []string{config.RouteSub}, served: sub, absent: rest},
		{
			name:   "публикация, rest и статистика",
			routes: []string{config.RoutePub, config.RouteRest, config.RouteStat},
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

// Маршрут сопоставляется вместе с методом: у оригинала Router.match ищет в
// this.routes[method], поэтому запрос неподходящим методом не совпадает ни с
// одним маршрутом и получает обычный 404 (docs/compatibility.md §1.1, §1.2).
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
		{http.MethodGet, "/server-stat/", "обслуживается"},
		{http.MethodPost, "/server-stat/", "404"},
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

// Ненайденный маршрут отвечает 404 с тем же Content-Type и тем же разрешающим
// заголовком CORS, что и обслуженные запросы (docs/compatibility.md §1.2).
func TestNotFoundCarriesPlainTextAndCORS(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/чужой/путь"))

	assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "незарегистрированный путь даёт 404")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "404 отдаётся text/plain")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит и на 404")
	assert.Emptyf(t, body(t, resp), "тело 404 пустое")
}

// HTTP-маршруты сопоставляются по префиксу вместе с query-строкой, поэтому и
// суффикс пути, и параметры запроса маршрут не ломают (FR-15, §1.2).
func TestHTTPRoutesMatchByPrefix(t *testing.T) {
	h := newFullHarness(t)

	for _, path := range []string{
		"/bitrix/sub/?CHANNEL_ID=" + channelID(t, chanPrivate),
		"/bitrix/sub/лишний-суффикс",
		"/bitrix/subws/лишний-суффикс",
		"/server-stat/?x=1",
	} {
		t.Run(path, func(t *testing.T) {
			assert.NotEqualf(t, http.StatusNotFound, status(t, h.do(get(t, path))),
				"префиксное сопоставление обязано принимать %s", path)
		})
	}
}

// Путь WebSocket-апгрейда сравнивается точно, HTTP-маршруты — по префиксу
// (FR-15, docs/compatibility.md §1.2). Асимметрия воспроизводится намеренно:
// клиентский код различает эти два случая.
//
// Обработчик апгрейда приходит в шаге 9; здесь фиксируется само правило —
// апгрейд на точный путь попадает в отдельную запись роутера, а на путь с
// суффиксом обслуживается long-polling'ом.
func TestWebSocketPathIsComparedExactly(t *testing.T) {
	h := newFullHarness(t)

	exact := h.do(upgrade(t, "/bitrix/subws/?CHANNEL_ID="+channelID(t, chanPrivate)))
	assert.Equalf(t, http.StatusNotImplemented, status(t, exact),
		"апгрейд на точный путь обязан попадать в запись WebSocket (обработчик — шаг 9)")

	suffixed := h.do(upgrade(t, "/bitrix/subws/x?CHANNEL_ID="+channelID(t, chanPrivate)))
	assert.NotEqualf(t, http.StatusNotImplemented, status(t, suffixed),
		"апгрейд на путь с суффиксом точного сравнения не проходит и обслуживается long-polling'ом")

	plain := h.do(get(t, "/bitrix/subws/"))
	assert.NotEqualf(t, http.StatusNotImplemented, status(t, plain),
		"обычный GET на тот же путь запись апгрейда обязана пропускать дальше")
}

// Запрос без заголовков апгрейда записью WebSocket не обслуживается, даже если
// путь совпал точно: у оригинала апгрейд — отдельное событие сервера, а не
// маршрут.
func TestWebSocketEntryRequiresUpgradeHeaders(t *testing.T) {
	h := newFullHarness(t)
	r := get(t, "/bitrix/subws/")
	r.Header.Set("Upgrade", "websocket") // без Connection: Upgrade апгрейда нет

	assert.NotEqualf(t, http.StatusNotImplemented, status(t, h.do(r)),
		"одного заголовка Upgrade для записи апгрейда недостаточно")
}

// Выигрывает первое совпадение по порядку регистрации, а не самый длинный
// префикс, как это делает http.ServeMux (§1.2).
func TestFirstRegisteredPrefixWins(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Paths.Sub = "/bitrix/"
		o.Paths.SubWS = "/bitrix/subws/"
	})

	// Маршрут sub регистрируется первым, поэтому его префикс «/bitrix/»
	// перехватывает и путь публикации.
	resp := h.do(get(t, "/bitrix/pub/"))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode,
		"путь обязан достаться первому зарегистрированному маршруту")
	assert.Equalf(t, "4010: Wrong Channel Id.", body(t, resp),
		"обслуживает подписка: она отвечает 4010 на запрос без CHANNEL_ID")
}

// Имя маршрута, которого не существует, — отказ сборки, а не молчаливо
// пропущенная запись: слушатель без ожидаемого маршрута выглядел бы рабочим.
func TestHandlerRejectsUnknownRouteName(t *testing.T) {
	h := newFullHarness(t)

	_, err := h.server.Handler([]string{config.RouteSub, "неизвестный"})

	require.Errorf(t, err, "неизвестное имя маршрута обязано валить сборку слушателя")
	assert.Containsf(t, err.Error(), "неизвестный", "ошибка обязана называть маршрут: %v", err)
}

// Неразбираемая запись в security.trusted_proxies — отказ сборки транспорта:
// сеть, которую не удалось разобрать, означала бы отсутствие доверия там, где
// эксплуатант его задал (NFR-20).
func TestNewRejectsUnparsableTrustedProxies(t *testing.T) {
	_, err := New(Options{
		Core: newFullHarness(t).core, Tenants: testTenants(t, testLimits()),
		Paths: testPaths(), TrustedProxies: []string{"10.0.0.1"},
	})

	require.Errorf(t, err, "запись без длины префикса не является CIDR")
	assert.Containsf(t, err.Error(), "10.0.0.1", "ошибка обязана называть запись: %v", err)
}

// Ядро и реестр арендаторов обязательны: без них первый же запрос упёрся бы в
// разыменование nil в горутине обработчика — оборванное соединение без единого
// внятного сообщения. Отказ при сборке честнее (NFR-13).
func TestNewRequiresCoreAndTenants(t *testing.T) {
	core := newFullHarness(t).core

	_, err := New(Options{Tenants: testTenants(t, testLimits()), Paths: testPaths()})
	require.Errorf(t, err, "транспорт без ядра собираться не должен")
	assert.Containsf(t, err.Error(), "ядра", "ошибка обязана называть недостающую зависимость: %v", err)

	_, err = New(Options{Core: core, Paths: testPaths()})
	require.Errorf(t, err, "транспорт без реестра арендаторов собираться не должен")
	assert.Containsf(t, err.Error(), "арендатор", "ошибка обязана называть недостающую зависимость: %v", err)
}
