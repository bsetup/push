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
	require.Equalf(t, 1, h.logs.count(msgTenantRefused), "отказ 4036 с логином записан, лог: %v", h.logs.all())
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

// 4036 публикации с логином Basic — запись warn, прореженная по маршруту, с
// причиной в атрибуте cause: опечатка в логине path_to_publish иначе теряла
// бы публикации молча. Логин на недоверенном маршруте записи не даёт.
func TestLoginRefusalIsWarnedOncePerRoute(t *testing.T) {
	h := newFullHarness(t, basicTenants(t))

	refusedPublication(t, h, "", basicAuth("portal-x", secretA), bodyWrongClientID)
	refusedPublication(t, h, "clientId=a", basicAuth("portal-b", secretB), bodyWrongClientID)
	refusedPublication(t, h, "", basicAuth("portal-off", secretOff), bodyWrongClientID)
	prefixed := post(t, "/portal-a"+publishTarget(chanPrivate), `{"n":1}`)
	prefixed.Header.Set("Authorization", basicAuth("portal-b", secretB))
	require.Equalf(t, bodyWrongClientID, body(t, h.do(prefixed)), "логин не равен id арендатора префикса — 4036")

	rec, ok := h.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4036 с логином обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись видна на уровне журнала по умолчанию")
	assert.Equalf(t, config.RoutePub, rec["route"], "запись называет маршрут")
	assert.EqualValuesf(t, 4036, rec["code"], "запись называет код")
	assert.Equalf(t, causeLogin, rec["cause"], "причина отказа — логин Basic: %v", rec)
	assert.Equalf(t, "203.0.113.7", rec["client"], "запись называет адрес клиента")
	assert.NotContainsf(t, fmt.Sprint(rec), "portal-x", "предъявленный логин не цитируется: %v", rec)
	assert.Equalf(t, 1, h.logs.count(msgTenantRefused), "записи прореживаются по маршруту, лог: %v", h.logs.all())

	quiet := newFullHarness(t, basicTenants(t))
	sub := get(t, subscribeTarget(t, chanPrivate, "clientId=zzz"))
	sub.Header.Set("Authorization", basicAuth("portal-a", secretA))
	assert.Equalf(t, bodyWrongClientID, body(t, quiet.do(sub)), "подписка с неизвестным clientId — 4036")
	assert.Zerof(t, quiet.logs.count(msgTenantRefused), "отказ подписки видит браузер — записи нет, лог: %v",
		quiet.logs.all())

	// Без basic-арендатора логин не селектор: 4036 по неизвестному clientId
	// вызвал не он — запись есть, но причиной логин не назван, и у
	// однопортальной установки за nginx с auth_basic тоже.
	networkOnly := newFullHarness(t, func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits,
			config.Tenant{ID: "portal-a", Key: testKey, ClientID: "a", Enabled: true, PublishAuth: config.PublishAuthNetwork},
			config.Tenant{ID: "portal-n", Key: testKey, ClientID: "n", Enabled: true, PublishAuth: config.PublishAuthNetwork},
		)
	})
	refusedPublication(t, networkOnly, "clientId=zzz", basicAuth("nginx-user", "nginx-password"), bodyWrongClientID)
	rec, ok = networkOnly.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4036 публикации записан и без логина, лог: %v", networkOnly.logs.all())
	assert.Nilf(t, rec["cause"], "логин, который реестр не учёл, отказа не вызывал: %v", rec)
}

// Любой отказ арендатора публикации доверенного маршрута — 4036 и 4025 —
// запись warn, прореженная по маршруту: портал кода ответа не читает, и
// неизвестный clientId, отключённый арендатор префикса или хоста, второй
// портал без признака на 127.0.0.1 иначе теряли бы публикации молча. Причина
// без пометки реестра атрибутом не называется — её несёт текст отказа.
func TestEveryTenantRefusalOfPublicationIsWarned(t *testing.T) {
	h := newFullHarness(t, basicTenants(t))

	refusedPublication(t, h, "clientId=zzz", "", bodyWrongClientID)
	rec, ok := h.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4036 по неизвестному clientId обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, config.RoutePub, rec["route"], "запись называет маршрут")
	assert.EqualValuesf(t, 4036, rec["code"], "запись называет код")
	assert.Nilf(t, rec["cause"], "отказ без пометки реестра причины в атрибуте не несёт: %v", rec)
	assert.Containsf(t, rec["error"], "zzz", "текст отказа называет clientId: %v", rec)

	disabledHarness := newFullHarness(t, basicTenants(t))
	disabled := post(t, "/portal-off"+publishTarget(chanPrivate), `{"n":1}`)
	disabled.Header.Set("Authorization", basicAuth("portal-off", secretOff))
	require.Equalf(t, bodyWrongClientID, body(t, disabledHarness.do(disabled)), "отключённый арендатор префикса — 4036")
	rec, ok = disabledHarness.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4036 отключённого арендатора обязан оставить запись, лог: %v", disabledHarness.logs.all())
	assert.EqualValuesf(t, 4036, rec["code"], "запись отключённого арендатора называет код")
	assert.Nilf(t, rec["cause"], "у отключённого арендатора пометки реестра нет: %v", rec)

	refusedPublication(t, h, "", "", bodyClientIDRequired)
	assert.Equalf(t, 1, h.logs.count(msgTenantRefused),
		"4036 и 4025 прореживаются одним ключом маршрута, лог: %v", h.logs.all())

	// 4025 — запрос не предъявил признака вовсе: второй портал без clientId,
	// логина и префикса публикует на общий адрес. Запись та же, с кодом 4025.
	unnamed := newFullHarness(t, basicTenants(t))
	refusedPublication(t, unnamed, "", "", bodyClientIDRequired)
	rec, ok = unnamed.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4025 публикации обязан оставить запись, лог: %v", unnamed.logs.all())
	assert.EqualValuesf(t, 4025, rec["code"], "запись называет код 4025")
	assert.Equalf(t, config.RoutePub, rec["route"], "запись называет маршрут")
	assert.Nilf(t, rec["cause"], "у 4025 пометки реестра нет: %v", rec)

	sub := get(t, subscribeTarget(t, chanPrivate, ""))
	quiet := newFullHarness(t, basicTenants(t))
	require.Equalf(t, bodyClientIDRequired, body(t, quiet.do(sub)), "подписка без признака — 4025")
	assert.Zerof(t, quiet.logs.count(msgTenantRefused), "отказ подписки видит браузер — записи нет, лог: %v",
		quiet.logs.all())
}

// 4036 публикации с clientId облачного режима — запись warn, прореженная по
// маршруту (ADR-0076, п. 6), с причиной cloud_client_id: портал публикует
// хешем лицензии, и расхождение с client_id арендатора иначе теряло бы
// публикации молча. Подписка с тем же clientId — недоверенный маршрут —
// записи не даёт: её отказ видит браузер.
func TestCloudClientIDRefusalIsWarnedOncePerRoute(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))
	unknown := "1" + cloudClientA[1:]

	require.Equalf(t, bodyWrongClientID, body(t, h.do(cloudText(t, "", unknown, sigCheckerA))),
		"неизвестный clientId публикации — 4036")
	prefixed := cloudText(t, "/portal-a", cloudClientB, sigCheckerA)
	require.Equalf(t, bodyWrongClientID, body(t, h.do(prefixed)), "clientId не арендатора префикса — 4036")

	rec, ok := h.logs.find(msgTenantRefused)
	require.Truef(t, ok, "4036 облачного clientId обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись видна на уровне журнала по умолчанию")
	assert.Equalf(t, config.RoutePub, rec["route"], "запись называет маршрут")
	assert.EqualValuesf(t, 4036, rec["code"], "запись называет код")
	assert.Equalf(t, causeCloudClientID, rec["cause"], "причина отказа — облачный clientId: %v", rec)
	assert.Equalf(t, 1, h.logs.count(msgTenantRefused), "записи прореживаются по маршруту, лог: %v", h.logs.all())

	quiet := newFullHarness(t, cloudProcess(t, cloudPortals))
	sub := get(t, "/subws/?CHANNEL_ID="+chanPrivate+"."+sigChannelA+"&clientId="+unknown)
	assert.Equalf(t, bodyWrongClientID, body(t, quiet.do(sub)), "подписка с неизвестным clientId — 4036")
	assert.Zerof(t, quiet.logs.count(msgTenantRefused), "недоверенный маршрут записи не даёт, лог: %v",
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

// Отказ защиты, который вернул обработчик, — подпись тела — publicationRefused
// отдаёт своему следу (ADR-0075, п. 12): одна запись warn и одна единица
// счётчика защиты с причиной; запись и счётчик отвергнутых публикаций его не
// повторяют. Сентинел 4026 без причины — расхождение проверки с моделью — не
// теряется на debug: запись error.
func TestPublicationRefusedHandsAuthRefusalToItsOwnTrace(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, basicTenants(t), withMetrics(spy))
	rq := &request{
		http: post(t, publishTarget(chanPrivate, "clientId=a"), `{"n":1}`), route: config.RoutePub,
		tenant: h.tenantOf(t, "a", ""), log: h.server.log,
	}
	refusal := fmt.Errorf("тело: %w", tenant.PublishRefusal{Reason: tenant.ReasonWrongSignature})

	recorded := h.server.publicationRefused(rq, refusal)

	assert.Truef(t, recorded, "отказ защиты записан своим следом: второй записи об ошибке публикации не нужно")
	assert.Equalf(t, []authRefusal{{"portal-a", "wrong_signature"}}, spy.publishAuthRefusals(),
		"отказ защиты считается один раз — счётчиком защиты с причиной")
	assert.Equalf(t, 1, h.logs.count(msgPublishAuthRefused), "одна запись об отказе защиты, лог: %v", h.logs.all())
	assert.Emptyf(t, spy.publicationRefusals(), "счётчик отвергнутых публикаций отказ защиты не считает")
	assert.Zerof(t, h.logs.count("публикация доверенного маршрута отвергнута"), "второй записи нет, лог: %v", h.logs.all())

	bare := fmt.Errorf("тело: %w", tenant.ErrPublishUnauthorized)

	assert.Truef(t, h.server.publicationRefused(rq, bare), "сентинел без причины — тоже отказ защиты")
	rec, ok := h.logs.find(msgPublishAuthUnnamed)
	require.Truef(t, ok, "сентинел без причины не теряется на debug, лог: %v", h.logs.all())
	assert.Equalf(t, "ERROR", rec["level"], "расхождение проверки с моделью — запись error")
	assert.Lenf(t, spy.publishAuthRefusals(), 1, "метка причины — только из закрытого набора: без причины не считается")
}

// Неверный HMAC тела облачного режима приходит из обработчика после чтения
// тела — текстового и protobuf, — и след у него ровно один: единица счётчика
// защиты с причиной wrong_signature и одна запись warn; ни счётчика
// отвергнутых публикаций, ни записи error общей точки.
func TestBodySignatureRefusalIsTracedOnce(t *testing.T) {
	for name, form := range map[string]func(t *testing.T) *http.Request{
		"текст": func(t *testing.T) *http.Request {
			return cloudText(t, "", cloudClientA, sigCheckerB[:40])
		},
		"protobuf": func(t *testing.T) *http.Request {
			return cloudProto(t, "", cloudClientA, sigCheckerA, protoPublishA)
		},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &metricsSpy{}
			h := newFullHarness(t, cloudProcess(t, cloudPortals), withMetrics(spy))

			resp := h.do(form(t))

			require.Equalf(t, bodyWrongSignature, body(t, resp), "неверная подпись тела — 4026")
			assert.Equalf(t, []authRefusal{{"portal-a", "wrong_signature"}}, spy.publishAuthRefusals(),
				"одна единица счётчика защиты")
			assert.Equalf(t, 1, h.logs.count(msgPublishAuthRefused), "одна запись warn, лог: %v", h.logs.all())
			assert.Emptyf(t, spy.publicationRefusals(), "счётчик отвергнутых публикаций отказ подписи не считает")
			assert.Zerof(t, h.logs.count("запрос не обслужен"), "общая точка не пишет отказ ошибкой, лог: %v",
				h.logs.all())
			rec, _ := h.logs.find(msgPublishAuthRefused)
			for _, value := range []string{cloudClientA, sigCheckerA, sigCheckerB[:40]} {
				assert.NotContainsf(t, fmt.Sprint(rec), value, "запись не называет ни clientId, ни подписи: %v", rec)
			}
		})
	}
}
