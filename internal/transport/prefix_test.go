package transport

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

func prefixTenants(t testing.TB) func(*tuning) {
	t.Helper()
	return func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits, prefixTenantList()...)
	}
}

func prefixTenantList(extra ...config.Tenant) []config.Tenant {
	return append([]config.Tenant{
		{
			ID: "portal-a", Key: testKey, ClientID: "a", Hosts: []string{"a.example"}, Enabled: true,
			PublishAuth: config.PublishAuthNetwork,
		},
		{
			ID: "portal-b", Key: testKey, ClientID: "b", Hosts: []string{"b.example"}, Enabled: true,
			PublishAuth: config.PublishAuthNetwork,
		},
		{ID: "portal-off", Key: testKey, ClientID: "off", Enabled: false, PublishAuth: config.PublishAuthNetwork},
	}, extra...)
}

func (h *harness) subscriberAt(t *testing.T, r *http.Request) <-chan *http.Response {
	t.Helper()
	before := h.core.Hub().Channels()
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(r) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > before },
		2*time.Second, time.Millisecond, "подписка обязана попасть в реестр соединений до публикации")
	return done
}

func TestPrefixNamesTenantOfPublication(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))
	toA := h.subscriberAt(t, get(t, subscribeTarget(t, chanPrivate, "clientId=a")))
	toB := h.subscriberAt(t, get(t, subscribeTarget(t, chanPrivate, "clientId=b")))

	resp := h.do(post(t, "/portal-a"+publishTarget(chanPrivate), `{"n":1}`))
	require.Equalf(t, http.StatusOK, status(t, resp), "публикация по префиксу обязана приниматься")

	got := frames(t, <-toA)
	require.Lenf(t, got, 1, "подписчик арендатора префикса обязан получить сообщение")
	assert.Equalf(t, `{"n":1}`, got[0].Text, "тело доходит до подписчика тем же, каким пришло")
	assert.Equalf(t, http.StatusNotModified, status(t, <-toB),
		"соседу на том же канале не доставлено: его опрос отвечает по таймауту")
}

func TestPrefixLongPollingCarriesCursorHeader(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	resp := h.do(get(t, "/portal-a"+subscribeTarget(t, chanPrivate)))

	assert.Equalf(t, http.StatusNotModified, status(t, resp), "опрос по префиксу обслуживается и отвечает по таймауту")
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"ответ опроса по префиксу несёт заголовок курсора")
}

func TestPrefixPreflightAnswersBeforeTenant(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	for _, target := range []string{"/portal-a/bitrix/subws/", "/portal-a/bitrix/sub/", "/portal-off/bitrix/subws/"} {
		resp := h.do(optionsRequest(t, target))

		assert.Equalf(t, http.StatusOK, status(t, resp), "preflight на %s обязан отвечать 200", target)
		assert.Equalf(t, "POST, GET, DELETE, OPTIONS", resp.Header.Get("Access-Control-Allow-Methods"),
			"на %s отвечает preflight маршрута sub", target)
	}

	resp := h.do(optionsRequest(t, "/portal-x/bitrix/subws/"))
	assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "неизвестный префикс маршрута не находит")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "404 неизвестного префикса несёт CORS")
	assert.Emptyf(t, body(t, resp), "тело 404 пустое")
}

func TestPrefixWithoutRouteIsNotFound(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	for _, target := range []string{
		"/portal-a",
		"/portal-a?clientId=a",
		"/portal-a/",
		"/portal-a/foo",
		"/portal-a/portal-b/bitrix/pub/",
		"/Portal-A/bitrix/pub/",
		"/PORTAL-A" + subscribeTarget(t, chanPrivate),
	} {
		t.Run(target, func(t *testing.T) {
			resp := h.do(get(t, target))

			assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "%s маршрута не находит", target)
			assert.Emptyf(t, body(t, resp), "тело 404 пустое")
		})
	}
}

// Любой сегмент известен, чтобы проверить каноничность независимо от грамматики id.
type knowsAnySegment struct{ tenant.KeyResolver }

func (knowsAnySegment) Known(string) bool { return true }

func TestCanonicalFormIsCheckedOnFullPathBeforePrefix(t *testing.T) {
	targets := []string{
		"/portal-a//bitrix/pub/",
		"/portal-a/%62itrix/pub/",
		"/portal-a/../bitrix/pub/",
		"/%70ortal-a/bitrix/pub/",
		"/../bitrix/pub/",
		"/%41/bitrix/pub/",
	}
	for name, tune := range map[string]func(*tuning){
		"реестр арендаторов":     prefixTenants(t),
		"реестр любых сегментов": func(o *tuning) { o.Tenants = knowsAnySegment{testTenants(t, o.Limits, prefixTenantList()...)} },
	} {
		t.Run(name, func(t *testing.T) {
			spy := &metricsSpy{}
			h := newFullHarness(t, tune, withMetrics(spy))

			for _, target := range targets {
				resp := h.do(get(t, target))

				assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "%s — неканонический путь", target)
				assert.Emptyf(t, body(t, resp), "%s отвергнут до маршрута и арендатора: тело пустое", target)
			}
			assert.Equalf(t, len(targets), spy.targets(), "каждый отказ — отказ каноничности")
		})
	}
}

func TestPrefixKeepsQuery(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	resp := h.do(get(t, "/portal-a/bitrix/pub/?CHANNEL_ID="+chanPrivate+"?clientId=b"))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "clientId за вторым «?» не предъявлен: обслуживает portal-a")
	assert.NotContainsf(t, body(t, resp), "4036", "расхождения префикса и clientId нет")
}

func TestPrefixMustAgreeWithClientID(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	for _, clientID := range []string{"b", "unknown"} {
		resp := h.do(get(t, "/portal-a"+subscribeTarget(t, chanPrivate, "clientId="+clientID)))

		assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4036 отображается в HTTP 400")
		assert.Equalf(t, "4036: Wrong Client Id.", body(t, resp), "префикс portal-a и clientId %q расходятся", clientID)
	}
}

func TestPrefixOutranksHostHeader(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))
	r := get(t, "/portal-a"+subscribeTarget(t, chanPrivate))
	r.Host = "b.example"
	done := h.subscriberAt(t, r)

	resp := h.do(post(t, publishTarget(chanPrivate, "clientId=a"), `{"n":1}`))
	require.Equalf(t, http.StatusOK, status(t, resp), "публикация portal-a принимается")

	got := frames(t, <-done)
	require.Lenf(t, got, 1, "подписка по префиксу принадлежит portal-a, а не арендатору Host")
	assert.Equalf(t, `{"n":1}`, got[0].Text, "доставлено сообщение portal-a")
}

func TestSingleTenantChecksClientIDUnderPrefix(t *testing.T) {
	h := newFullHarness(t)

	refused := h.do(get(t, "/default"+subscribeTarget(t, chanPrivate, "clientId=foreign")))
	assert.Equalf(t, "4036: Wrong Client Id.", body(t, refused), "префикс и чужой clientId расходятся")

	served := h.do(get(t, subscribeTarget(t, chanPrivate, "clientId=foreign")))
	assert.Equalf(t, http.StatusNotModified, status(t, served), "без префикса единственный обслуживает любой clientId")
}

func TestDisabledTenantByPrefixAnswers4036(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	for route, r := range map[string]*http.Request{
		config.RoutePub:  post(t, "/portal-off"+publishTarget(chanPrivate), `{"n":1}`),
		config.RouteSub:  get(t, "/portal-off"+subscribeTarget(t, chanPrivate)),
		config.RouteRest: post(t, "/portal-off"+restTarget(channelPair(t, chanPrivate, chanPublic)), ""),
	} {
		resp := h.do(r)

		assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "%s: 4036 отображается в HTTP 400", route)
		assert.Equalf(t, "4036: Wrong Client Id.", body(t, resp), "%s: арендатор префикса отключён", route)
	}
}

func TestPrefixFollowsTenantReload(t *testing.T) {
	src := tenant.NewConfigSource(prefixTenantList())
	reg := tenant.NewRegistry(tenant.Default{Algo: "sha1"}, src)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр загружается")
	h := newFullHarness(t, func(o *tuning) { o.Tenants = reg })
	target := "/portal-c" + subscribeTarget(t, chanPrivate)

	assert.Equalf(t, http.StatusNotFound, status(t, h.do(get(t, target))), "до перезагрузки portal-c неизвестен")

	src.Replace(prefixTenantList(config.Tenant{
		ID: "portal-c", Key: testKey, ClientID: "c", Enabled: true, PublishAuth: config.PublishAuthNetwork,
	}))
	require.NoErrorf(t, reg.Reload(t.Context()), "перезагрузка с portal-c проходит")
	assert.Equalf(t, http.StatusNotModified, status(t, h.do(get(t, target))),
		"добавленный перезагрузкой арендатор доступен по префиксу")

	src.Replace(prefixTenantList())
	require.NoErrorf(t, reg.Reload(t.Context()), "перезагрузка без portal-c проходит")
	assert.Equalf(t, http.StatusNotFound, status(t, h.do(get(t, target))), "удалённый арендатор снова 404")
}
