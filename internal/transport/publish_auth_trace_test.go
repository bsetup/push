package transport

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/tenant"
)

// След отказа защиты публикации (ADR-0075, п. 12): портал кода ответа не
// читает, и потерянную публикацию видно только по счётчику
// bsetup_push_publish_auth_refused_total и записи warn.

// refusedPublication — текстовая публикация в portal-a с предъявлением auth;
// ответ обязан быть отказом want.
func refusedPublication(t *testing.T, h *harness, query, auth, want string) {
	t.Helper()
	r := post(t, publishTarget(chanPrivate, query), `{"n":1}`)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	require.Equalf(t, want, body(t, h.do(r)), "публикация %s с %q отвергается", query, auth)
}

// Поток отказов одного арендатора и одной причины — одна запись на окно,
// метрика — каждый. Ключ записи — арендатор и причина: другая причина и
// другой арендатор пишутся своей записью сразу.
func TestPublishAuthRefusalsAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, basicTenants(t), withMetrics(spy))
	clk := withClock(h)

	const refusals = 20
	for range refusals {
		refusedPublication(t, h, "clientId=a", "", bodyWrongSignature)
	}

	require.Lenf(t, spy.publishAuthRefusals(), refusals, "метрика обязана считать каждый отказ")
	rec, ok := h.logs.find(msgPublishAuthRefused)
	require.Truef(t, ok, "отказ обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись видна на уровне журнала по умолчанию")
	assert.Equalf(t, "portal-a", rec["tenant"], "запись называет найденного арендатора")
	assert.Equalf(t, "no_password", rec["reason"], "запись называет причину значением метки")
	assert.Equalf(t, http.MethodPost, rec["method"], "запись называет метод: POST публикует, GET спрашивает присутствие")
	assert.Equalf(t, "203.0.113.7", rec["client"], "запись называет адрес клиента")
	assert.NotEmptyf(t, rec["request_id"], "запись несёт request_id")

	refusedPublication(t, h, "clientId=a", basicAuth("portal-a", secretB), bodyWrongSignature)
	refusedPublication(t, h, "clientId=b", "", bodyWrongSignature)
	assert.Equalf(t, 3, h.logs.count(msgPublishAuthRefused),
		"другая причина и другой арендатор — свои записи, лог: %v", h.logs.all())

	clk.advance(logrepeat.DefaultWindow)
	refusedPublication(t, h, "clientId=a", "", bodyWrongSignature)
	var next map[string]any
	for _, r := range h.logs.all() {
		if r["msg"] == msgPublishAuthRefused && r["suppressed"] != nil {
			next = r
		}
	}
	require.NotNilf(t, next, "первая запись следующего окна называет пропущенные, лог: %v", h.logs.all())
	assert.InDeltaf(t, float64(refusals-1), next["suppressed"], 0, "пропущено %d записей окна", refusals-1)
}

// Ни логина, ни пароля, ни clientId, ни заголовка Authorization в записях
// отказов нет (NFR-22): пароль и есть секрет, а логин из перепутанных местами
// полей userinfo — тоже он.
func TestPublishAuthRecordsCarryNoCredentials(t *testing.T) {
	const clientID = "client-id-of-portal-a"
	h := newFullHarness(t, func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits,
			config.Tenant{
				ID: "portal-a", Key: testKey, ClientID: clientID, Enabled: true,
				PublishAuth: config.PublishAuthBasic, PublishSecret: secretA,
			},
			config.Tenant{
				ID: "portal-b", Key: testKey, ClientID: "b", Enabled: true,
				PublishAuth: config.PublishAuthBasic, PublishSecret: secretB,
			},
		)
	})
	wrong := basicAuth("portal-a", secretB)
	swapped := basicAuth(secretA, "portal-a")

	refusedPublication(t, h, "clientId="+clientID, wrong, bodyWrongSignature)
	refusedPublication(t, h, "", swapped, bodyWrongClientID)

	require.Equalf(t, 1, h.logs.count(msgPublishAuthRefused), "отказ 4026 записан, лог: %v", h.logs.all())
	require.Equalf(t, 1, h.logs.count(msgLoginRefused), "отказ 4036 с логином записан, лог: %v", h.logs.all())
	log := fmt.Sprint(h.logs.all())
	for name, secret := range map[string]string{
		"секрет portal-a": secretA, "секрет portal-b": secretB,
		"заголовок Basic": strings.TrimPrefix(wrong, "Basic "),
		"заголовок Basic с перепутанными полями": strings.TrimPrefix(swapped, "Basic "),
	} {
		assert.NotContainsf(t, log, secret, "%s не попадает в журнал (NFR-22)", name)
	}
	rec, _ := h.logs.find(msgPublishAuthRefused)
	assert.NotContainsf(t, fmt.Sprint(rec), clientID, "запись 4026 не называет clientId: %v", rec)
}

// 4036 публикации с логином Basic — запись warn, прореженная по маршруту:
// опечатка в логине path_to_publish иначе теряла бы публикации молча. 4036
// без логина и логин на недоверенном маршруте этой записи не дают.
func TestLoginRefusalIsWarnedOncePerRoute(t *testing.T) {
	h := newFullHarness(t, basicTenants(t))

	refusedPublication(t, h, "", basicAuth("portal-x", secretA), bodyWrongClientID)
	refusedPublication(t, h, "clientId=a", basicAuth("portal-b", secretB), bodyWrongClientID)
	refusedPublication(t, h, "", basicAuth("portal-off", secretOff), bodyWrongClientID)
	prefixed := post(t, "/portal-a"+publishTarget(chanPrivate), `{"n":1}`)
	prefixed.Header.Set("Authorization", basicAuth("portal-b", secretB))
	require.Equalf(t, bodyWrongClientID, body(t, h.do(prefixed)), "логин не равен id арендатора префикса — 4036")

	rec, ok := h.logs.find(msgLoginRefused)
	require.Truef(t, ok, "4036 с логином обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись видна на уровне журнала по умолчанию")
	assert.Equalf(t, config.RoutePub, rec["route"], "запись называет маршрут")
	assert.EqualValuesf(t, 4036, rec["code"], "запись называет код")
	assert.Equalf(t, "203.0.113.7", rec["client"], "запись называет адрес клиента")
	assert.NotContainsf(t, fmt.Sprint(rec), "portal-x", "предъявленный логин не цитируется: %v", rec)
	assert.Equalf(t, 1, h.logs.count(msgLoginRefused), "записи прореживаются по маршруту, лог: %v", h.logs.all())

	quiet := newFullHarness(t, basicTenants(t))
	refusedPublication(t, quiet, "clientId=zzz", "", bodyWrongClientID)
	sub := get(t, subscribeTarget(t, chanPrivate, "clientId=zzz"))
	sub.Header.Set("Authorization", basicAuth("portal-a", secretA))
	assert.Equalf(t, bodyWrongClientID, body(t, quiet.do(sub)), "подписка с неизвестным clientId — 4036")
	assert.Zerof(t, quiet.logs.count(msgLoginRefused), "4036 без логина доверенного маршрута записи не даёт, лог: %v",
		quiet.logs.all())
}

// Отказы защиты стоят до ограничителя частоты (ADR-0075, п. 11) и корзину не
// тратят: портал B, называющий арендатора A без его пароля, не выбирает
// корзину пары (A, источник), и публикация A с того же адреса проходит.
func TestPublishAuthRefusalSparesRateLimitBucket(t *testing.T) {
	at := time.Unix(1785874935, 0)
	spy := &metricsSpy{}
	h := newFullHarness(t, basicTenants(t), withMetrics(spy), func(o *tuning) {
		o.Limits.RateLimitEnabled = true
		o.Limits.RateLimitPubRPS = 1
		o.Limits.RateLimitPubBurst = 1
		o.Now = func() time.Time { return at }
	})

	for _, auth := range []string{"", basicAuth("portal-a", secretB), basicAuth("", secretB), "", ""} {
		refusedPublication(t, h, "clientId=a", auth, bodyWrongSignature)
	}
	refusedPublication(t, h, "clientId=a", basicAuth("portal-b", secretB), bodyWrongClientID)

	for _, want := range []string{"", "4029: Too many connections"} {
		refusedPublication(t, h, "clientId=a", basicAuth("portal-a", secretA), want)
	}
	assert.Equalf(t, []string{"pub"}, spy.rateLimits(), "корзину выбрала только публикация самого A")
}

// Отказ защиты пишет и считает свой след; запись и счётчик отвергнутых
// публикаций его не повторяют (ADR-0075, п. 12) — и тот, что зовёт обработчик
// публикации после разбора тела.
func TestPublicationRefusedLeavesAuthRefusalToItsOwnTrace(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, basicTenants(t), withMetrics(spy))
	rq := &request{
		http: post(t, publishTarget(chanPrivate, "clientId=a"), `{"n":1}`), route: config.RoutePub,
		tenant: h.tenantOf(t, "a", ""), log: h.server.log,
	}
	refusal := fmt.Errorf("тело: %w", tenant.PublishRefusal{Reason: tenant.ReasonWrongPassword})

	recorded := h.server.publicationRefused(rq, refusal)

	assert.Truef(t, recorded, "отказ защиты уже записан своим следом: второй записи об ошибке публикации не нужно")
	assert.Emptyf(t, spy.publicationRefusals(), "счётчик отвергнутых публикаций отказ защиты не считает")
	assert.Zerof(t, h.logs.count("публикация доверенного маршрута отвергнута"), "второй записи нет, лог: %v", h.logs.all())
}
