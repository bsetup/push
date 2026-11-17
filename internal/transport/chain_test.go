package transport

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// routeProbes — по одному запросу на каждый из трёх HTTP-маршрутов. Метод
// значим: он входит в ключ роутера, и чужой метод даёт 404 вместо маршрута
// (docs/compatibility.md §1.1).
func routeProbes() []struct{ Route, Path, Method string } {
	return []struct{ Route, Path, Method string }{
		{config.RouteSub, "/bitrix/sub/", http.MethodGet},
		{config.RoutePub, "/bitrix/pub/", http.MethodGet},
		{config.RouteRest, "/bitrix/rest/", http.MethodPost},
	}
}

// twoTenants — два арендатора, различимые по clientId и Host. При двух и более
// арендаторах коды 4025 и 4036 становятся достижимы (docs/compatibility.md §4.4),
// а способ защиты публикации объявлен у каждого (FR-62).
func twoTenants(t *testing.T) func(*tuning) {
	t.Helper()
	return func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits,
			config.Tenant{
				ID: "portal-a", Key: testKey, ClientID: "a", Hosts: []string{"a.example"}, Enabled: true,
				PublishAuth: config.PublishAuthNetwork,
			},
			config.Tenant{
				ID: "portal-b", Key: testKey, ClientID: "b", Hosts: []string{"b.example"}, Enabled: true,
				PublishAuth: config.PublishAuthNetwork,
			},
		)
	}
}

func post(t *testing.T, target, payload string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(payload))
	r.RemoteAddr = testPeerAddr
	return r
}

// --- размер тела (FR-20) ---

// Тело сверх limits.max_payload даёт 413 до входа в разбор и до вызова ядра.
// Запрос здесь — настоящая публикация с валидным CHANNEL_ID и сроком жизни:
// дойди она до обработчика, в хранилище осталась бы запись, и её отсутствие
// доказывает отбраковку до ядра.
func TestPayloadOverLimitAnswers413BeforeHandler(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = 64 })

	r := post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))
	r.Header.Set("Message-Expiry", "3600")
	resp := h.do(r)

	assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "тело сверх предела даёт 413 (FR-20)")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"),
		"без CORS-заголовка браузер не покажет клиентскому JS даже статус отказа")
	assert.Equalf(t, "close", resp.Header.Get("Connection"),
		"недочитанное тело обязано рвать соединение, иначе его хвост собьёт следующий запрос keep-alive")
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")

	last, err := h.core.LastID(t.Context(), h.tenantOf(t, "", ""), []channel.Ref{{Private: mustID(t, chanPrivate)}})
	require.NoErrorf(t, err, "последний идентификатор канала обязан читаться")
	assert.Truef(t, last.IsZero(), "запрос сверх предела не должен доходить до публикации")

	rec, ok := h.logs.find("тело запроса больше предела")
	require.Truef(t, ok, "отказ по размеру обязан оставлять запись в логе, лог: %v", h.logs.all())
	assert.NotEmptyf(t, rec["request_id"], "request_id обязан быть и на отбраковке до разбора (NFR-15)")
}

// 413 и 4001 транспортные и отвечают раньше прикладных кодов арендатора: тело
// сверх предела и признак протокола v5 отбраковываются даже тогда, когда
// арендатор запроса не определяется вовсе. Порядок объявлен в обвязке явно, и
// проверять его надо именно в паре — по отдельности каждая ветка проходит и при
// обратном порядке.
func TestTransportRejectionsOutrankTenantFailure(t *testing.T) {
	tests := []struct {
		name    string
		request func(t *testing.T) *http.Request
		status  int
		body    string
	}{
		{
			name:    "тело сверх предела при неопределимом арендаторе",
			request: func(t *testing.T) *http.Request { return post(t, "/bitrix/pub/", strings.Repeat("x", 65)) },
			status:  http.StatusRequestEntityTooLarge,
			body:    "",
		},
		{
			name:    "признак v5 при неопределимом арендаторе",
			request: func(t *testing.T) *http.Request { return get(t, "/bitrix/pub/?token=test") },
			status:  http.StatusBadRequest,
			body:    "4001: Protocol v5 is not supported.",
		},
		{
			name: "признак v5 при неизвестном арендаторе",
			request: func(t *testing.T) *http.Request {
				return get(t, "/bitrix/pub/?clientId=unknown-portal&jsonRpc=true")
			},
			status: http.StatusBadRequest,
			body:   "4001: Protocol v5 is not supported.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFullHarness(t, twoTenants(t), func(o *tuning) { o.Limits.MaxPayload = 64 })

			resp := h.do(tt.request(t))

			assert.Equalf(t, tt.status, resp.StatusCode, "транспортный отказ обязан отвечать раньше 4025/4036")
			assert.Equalf(t, tt.body, body(t, resp), "тело обязано принадлежать транспортному отказу, а не арендатору")
		})
	}
}

// Транспортные отказы упорядочены между собой так, как объявлено в обвязке:
// размер тела (413) раньше признака протокола v5 (4001), а v5 раньше
// ограничителя частоты (4029). Каждая пара проверяется запросом, виноватым в
// обоих сразу: по отдельности ветка проходит и при обратном порядке.
func TestTransportRejectionsAreOrdered(t *testing.T) {
	t.Run("413 раньше 4001", func(t *testing.T) {
		h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = 64 })

		resp := h.do(post(t, publishTarget(chanPrivate, "token=v5"), strings.Repeat("x", 65)))

		assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "тело сверх предела отвечает раньше признака v5")
		assert.Emptyf(t, body(t, resp), "у 413 тела нет — не 4001")
	})

	t.Run("4001 раньше 4029", func(t *testing.T) {
		h := newFullHarness(t, rateLimited())
		spent := h.do(get(t, subscribeTarget(t, chanPrivate)))
		require.NoErrorf(t, spent.Body.Close(), "тело ответа закрывается")

		resp := h.do(get(t, subscribeTarget(t, chanPrivate, "jsonRpc=true")))

		assert.Equalf(t, "4001: Protocol v5 is not supported.", body(t, resp),
			"признак v5 отвечает раньше исчерпанной корзины ограничителя")
	})
}

// Предел размера тела — поарендный (FR-44): арендатор со своим max_payload
// действует, даже когда общий предел на порядок больше.
func TestPayloadLimitIsPerTenant(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits, config.Tenant{
			ID: "portal-a", Key: testKey, Enabled: true,
			Limits: config.Limits{MaxPayload: 32},
		})
	})

	resp := h.do(post(t, "/bitrix/pub/", strings.Repeat("x", 33)))
	defer func() { require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается") }()

	assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode,
		"собственный max_payload арендатора обязан действовать, а не игнорироваться молча")
}

// Отображение ошибки MaxBytesReader в 413 идёт по типу, а не по тексту: строка
// с тем же содержимым отказом размера не является. На живом теле тот же путь
// проверяет TestPublishRejectsOversizedChunkedBody — здесь проверяется сама
// точка выхода.
func TestFailMapsMaxBytesErrorTo413(t *testing.T) {
	h := newFullHarness(t)
	r := post(t, "/bitrix/rest/", "")
	rq := &request{http: r, query: searchParams(r), log: h.server.log}
	rec := httptest.NewRecorder()

	h.server.failRequest(rec, rq, errors.New("чтение тела: "+(&http.MaxBytesError{Limit: 64}).Error()))
	assert.NotEqualf(t, http.StatusRequestEntityTooLarge, rec.Code,
		"строка с тем же текстом ошибкой размера не является — отображение обязано идти по типу, а не по тексту")

	rec = httptest.NewRecorder()
	h.server.failRequest(rec, rq, &http.MaxBytesError{Limit: 64})

	assert.Equalf(t, http.StatusRequestEntityTooLarge, rec.Code,
		"переполнение MaxBytesReader — транспортный отказ 413, а не 500 (FR-20)")
}

// --- протокол v5 (FR-48, ADR-0011) ---

// Признаки пятой версии протокола отвергаются кодом 4001 на каждом из трёх
// HTTP-маршрутов, с записью в логе и не доходя до ядра.
func TestProtocolV5MarkersRejectedOnEveryRoute(t *testing.T) {
	for _, marker := range []string{"token=test", "jsonRpc=true"} {
		for _, probe := range routeProbes() {
			route := probe.Route
			t.Run(route+" "+marker, func(t *testing.T) {
				h := newFullHarness(t)

				r := get(t, probe.Path+"?"+marker)
				r.Method = probe.Method
				resp := h.do(r)

				assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4001 отображается в HTTP 400")
				assert.Equalf(t, "4001: Protocol v5 is not supported.", body(t, resp),
					"тело отказа — «<код>: <текст>» дословно (FR-25)")
				assert.Zerof(t, h.core.Hub().Channels(),
					"запрос с признаком v5 не должен доходить до push: подписки не возникает")

				rec, ok := h.logs.find("отклонён запрос протокола v5")
				require.Truef(t, ok, "отклонение обязано оставлять запись в логе (ADR-0011), лог: %v", h.logs.all())
				assert.NotEmptyf(t, rec["request_id"],
					"request_id ставится первым шагом обвязки — он обязан быть и на самой ранней отбраковке (NFR-15)")
				assert.Equalf(t, route, rec["route"], "запись обязана называть маршрут")
				assert.Equalf(t, strings.Split(marker, "=")[0], rec["marker"], "запись обязана называть сработавший признак")
				assert.Equalf(t, "203.0.113.7", rec["client"], "запись обязана называть адрес клиента")
			})
		}
	}
}

// Портал с включённым протоколом v5 шлёт такие запросы потоком, и запись на
// каждый заливала бы журнал: он получает одну запись на окно
// прореживания, а метрика считает каждый отказ (NFR-13).
func TestProtocolV5RejectionsAreThinnedInLogButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	const requests = 20
	for range requests {
		resp := h.do(get(t, "/bitrix/sub/?token=test"))
		require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "каждый запрос v5 отвергается, а не только первый")
		require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")
	}

	assert.Equalf(t, 1, h.logs.count("отклонён запрос протокола v5"),
		"%d отказов подряд обязаны дать одну запись в журнале, лог: %v", requests, h.logs.all())
	_, v5 := spy.rejections()
	assert.Equalf(t, requests, v5, "метрика обязана считать каждый отказ, а не прореженные")
}

// Значение, отличное от «true», признаком v5 не является: разбор строгий, как и
// у binaryMode (docs/compatibility.md §2.1).
func TestProtocolV5MarkersAreCompiledStrictly(t *testing.T) {
	h := newFullHarness(t)

	for _, query := range []string{"jsonRpc=false", "jsonRpc=1", "jsonRpc=True", "token="} {
		t.Run(query, func(t *testing.T) {
			// Запрос во всём остальном исправен: без CHANNEL_ID статистика
			// каналов ответила бы 4017, и отказ признака v5 стал бы неотличим
			// от отказа пустого списка (§1.4).
			resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"&"+query))
			defer func() { require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается") }()

			assert.NotEqualf(t, http.StatusBadRequest, resp.StatusCode,
				"%q — не признак протокола v5 и отвергаться не должен", query)
		})
	}
}

// Адрес источника, попадающий в лог и в ключ ограничителя частоты, берётся с
// учётом security.trusted_proxies (NFR-20): за обратным прокси из доверенной
// сети виден адрес клиента, а не самого прокси.
func TestClientAddressComesFromTrustedProxyChain(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.TrustedProxies = []string{"203.0.113.0/24"} })
	r := get(t, "/bitrix/sub/?token=test")
	r.Header.Set("X-Forwarded-For", "198.51.100.77")

	resp := h.do(r)
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")

	rec, ok := h.logs.find("отклонён запрос протокола v5")
	require.Truef(t, ok, "отклонение обязано оставлять запись в логе, лог: %v", h.logs.all())
	assert.Equalf(t, "198.51.100.77", rec["client"],
		"за доверенным прокси в логе обязан быть адрес клиента, а не адрес прокси")
}

// Тот же заголовок от недоверенного пира игнорируется: иначе клиент назначал бы
// себе адрес сам и обходил бы ограничитель частоты одной строкой заголовка.
func TestClientAddressIgnoresChainFromUntrustedPeer(t *testing.T) {
	h := newFullHarness(t)
	r := get(t, "/bitrix/sub/?token=test")
	r.Header.Set("X-Forwarded-For", "198.51.100.77")

	resp := h.do(r)
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")

	rec, ok := h.logs.find("отклонён запрос протокола v5")
	require.Truef(t, ok, "отклонение обязано оставлять запись в логе, лог: %v", h.logs.all())
	assert.Equalf(t, "203.0.113.7", rec["client"],
		"без доверенных сетей заголовку цепочки верить нельзя — в логе адрес пира")
}

// --- идентификатор запроса (NFR-15) ---

// Каждая запись лога, относящаяся к запросу, несёт request_id, и у разных
// запросов он разный.
func TestRequestIDStampsRecordsOfRequest(t *testing.T) {
	h := newFullHarness(t)

	first := h.do(get(t, "/bitrix/pub/"))
	require.NoErrorf(t, first.Body.Close(), "тело ответа закрывается")
	second := h.do(get(t, "/bitrix/pub/"))
	require.NoErrorf(t, second.Body.Close(), "тело ответа закрывается")

	records := h.logs.all()
	ids := map[string]bool{}
	for _, rec := range records {
		// Запрос статистики каналов без CHANNEL_ID оставляет ровно одну запись
		// на запрос — по ней и видно, что идентификаторы у запросов разные.
		if rec["msg"] != "список каналов не разобран, статистика соберётся по пустому списку" {
			continue
		}
		id, _ := rec["request_id"].(string)
		require.NotEmptyf(t, id, "запись запроса обязана нести request_id, запись: %v", rec)
		ids[id] = true
	}
	assert.Lenf(t, ids, 2, "два запроса обязаны получить разные идентификаторы, найдено %v", ids)
}

// --- арендатор (FR-45) ---

// Предъявленный, но неизвестный clientId — 4036.
func TestUnknownTenantAnswers4036(t *testing.T) {
	h := newFullHarness(t, twoTenants(t))

	resp := h.do(get(t, "/bitrix/sub/?clientId=unknown-portal"))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4036 отображается в HTTP 400")
	assert.Equalf(t, "4036: Wrong Client Id.", body(t, resp), "неизвестный арендатор даёт 4036")
}

// Ни clientId, ни известный Host при нескольких арендаторах — 4025.
func TestUndeterminedTenantAnswers4025(t *testing.T) {
	h := newFullHarness(t, twoTenants(t))

	resp := h.do(get(t, "/bitrix/sub/"))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4025 отображается в HTTP 400")
	assert.Equalf(t, "4025: Client Id is required.", body(t, resp), "неопределимый арендатор даёт 4025")
}

// Арендатор определяется и по заголовку Host, когда clientId не передан (FR-41).
func TestTenantResolvedByHostHeader(t *testing.T) {
	h := newFullHarness(t, twoTenants(t))
	r := get(t, "/bitrix/sub/")
	r.Host = "b.example"

	resp := h.do(r)

	assert.NotEqualf(t, "4025: Client Id is required.", body(t, resp),
		"арендатор обязан определяться по Host, когда clientId не передан")
}

// --- частота запросов (FR-36, ADR-0018) ---

func rateLimited() func(*tuning) {
	return func(o *tuning) {
		o.Limits.RateLimitEnabled = true
		o.Limits.RateLimitSubRPS = 1
		o.Limits.RateLimitSubBurst = 1
	}
}

// Превышение частоты отклоняется тем же кодом 4029 → HTTP 429, что и лимит
// связей канала: собственного кода у ограничителя нет.
func TestRateLimitRejectsExcessRequests(t *testing.T) {
	h := newFullHarness(t, rateLimited())

	first := h.do(get(t, subscribeTarget(t, chanPrivate, "mid=not-a-cursor")))
	require.NoErrorf(t, first.Body.Close(), "тело ответа закрывается")
	second := h.do(get(t, "/bitrix/sub/?CHANNEL_ID="+channelID(t, chanPrivate)))

	assert.Equalf(t, http.StatusTooManyRequests, second.StatusCode, "4029 отображается в HTTP 429")
	assert.Equalf(t, "4029: Too many connections", body(t, second),
		"текст кода 4029 воспроизводится дословно, без дописанной точки (FR-25)")
}

// Ограничитель выключен по умолчанию (FR-36): без явного включения поток
// запросов не отклоняется.
func TestRateLimitIsOffByDefault(t *testing.T) {
	h := newFullHarness(t)

	for range 3 {
		resp := h.do(get(t, "/bitrix/sub/"))
		assert.NotEqualf(t, http.StatusTooManyRequests, resp.StatusCode,
			"без limits.rate_limit_enabled ограничитель не действует")
		require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")
	}
}

// --- безусловность preflight (FR-19) ---

// CORS-preflight отвечает раньше резолюции арендатора и ограничителя частоты:
// провалившийся preflight закрывает браузеру и сам запрос, поэтому ни 4025, ни
// 4029 на нём появиться не могут.
func TestPreflightAnswersBeforeTenantAndRateLimit(t *testing.T) {
	h := newFullHarness(t, twoTenants(t), rateLimited())

	// Первый запрос выбирает всю корзину ограничителя.
	spent := h.do(get(t, "/bitrix/sub/?clientId=a&CHANNEL_ID="+channelID(t, chanPrivate)))
	require.NoErrorf(t, spent.Body.Close(), "тело ответа закрывается")

	resp := h.do(optionsRequest(t, "/bitrix/sub/"))

	assert.Equalf(t, http.StatusOK, resp.StatusCode,
		"preflight обязан отвечать 200 и без clientId, и при исчерпанной корзине ограничителя")
	assert.Emptyf(t, body(t, resp), "тело preflight пустое")
}

// FR-53: соединение, подписанное диагностическим ключом, помечается тестовым, и
// отказ по размеру тела для него не журналируется. Это воспроизведение
// testConnectionKey оригинала: нагрузочный стенд не должен засорять лог, а
// сам отказ остаётся отказом — 413 приходит и ему.
func TestPayloadRejectionOfDiagnosticRequestIsNotLogged(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	h := newFullHarness(t, func(o *tuning) {
		o.Limits.MaxPayload = 64
		o.Tenants = testTenantsWithTestKey(t, o.Limits, diagKey)
	})

	r := post(t, "/bitrix/pub/?CHANNEL_ID="+diagnosticChannel(t, diagKey, chanPrivate), strings.Repeat("x", 65))
	r.Header.Set("Message-Expiry", "3600")
	resp := h.do(r)

	assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode,
		"диагностическая пометка отменяет запись в лог, а не сам отказ (FR-20)")
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")

	_, logged := h.logs.find("тело запроса больше предела")
	assert.Falsef(t, logged, "для диагностического запроса запись в лог обязана подавляться, лог: %v", h.logs.all())
}

// Тот же отказ у обычного клиента журналируется: подавление действует только по
// предъявленному диагностическому ключу, а не по одному его наличию в конфиге.
func TestPayloadRejectionOfOrdinaryRequestIsLoggedWithTestKeyConfigured(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	h := newFullHarness(t, func(o *tuning) {
		o.Limits.MaxPayload = 64
		o.Tenants = testTenantsWithTestKey(t, o.Limits, diagKey)
	})

	r := post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))
	r.Header.Set("Message-Expiry", "3600")
	resp := h.do(r)
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")

	_, logged := h.logs.find("тело запроса больше предела")
	assert.Truef(t, logged, "боевой отказ по размеру обязан оставаться в логе, лог: %v", h.logs.all())
}

// testTenantsWithTestKey — реестр арендаторов с заданным security.test_key.
func testTenantsWithTestKey(t *testing.T, limits config.Limits, testKey string) *tenant.Registry {
	t.Helper()
	reg := tenant.FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1", TestKey: testKey},
		Limits:     limits,
		TenantList: []config.Tenant{{ID: "default", Key: testKey + " не он", Enabled: true, Limits: limits}},
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	return reg
}

// diagnosticChannel — CHANNEL_ID, подписанный диагностическим ключом (схема №1).
func diagnosticChannel(t *testing.T, key, hexID string) string {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(hexID))
	return hexID + "." + hex.EncodeToString(mac.Sum(nil))
}
