package transport

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

const (
	// Символы секретов не меняются при rawurlencode портала.
	secretA   = "publish-secret-of-portal-a.0123456789"
	secretB   = "publish-secret-of-portal-b.0123456789"
	secretOff = "publish-secret-of-portal-off.01234567"

	bodyWrongSignature   = "4026: Wrong request signature."
	bodyWrongClientID    = "4036: Wrong Client Id."
	bodyClientIDRequired = "4025: Client Id is required."
)

func basicTenants(t testing.TB) func(*tuning) {
	t.Helper()
	return func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits,
			config.Tenant{
				ID: "portal-a", Key: testKey, ClientID: "a", Hosts: []string{"a.example"}, Enabled: true,
				PublishAuth: config.PublishAuthBasic, PublishSecret: secretA,
			},
			config.Tenant{
				ID: "portal-b", Key: testKey, ClientID: "b", Hosts: []string{"b.example"}, Enabled: true,
				PublishAuth: config.PublishAuthBasic, PublishSecret: secretB,
			},
			config.Tenant{
				ID: "portal-n", Key: testKey, ClientID: "n", Hosts: []string{"n.example"}, Enabled: true,
				PublishAuth: config.PublishAuthNetwork,
			},
			config.Tenant{
				ID: "portal-off", Key: testKey, ClientID: "off", Enabled: false,
				PublishAuth: config.PublishAuthBasic, PublishSecret: secretOff,
			},
		)
	}
}

func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

type authRefusal struct {
	tenant string
	reason string
}

func (m *metricsSpy) PublishAuthRefused(tenant, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.auth = append(m.auth, authRefusal{tenant, reason})
}

func (m *metricsSpy) publishAuthRefusals() []authRefusal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]authRefusal(nil), m.auth...)
}

// query передаётся без начального «&».
type publication struct {
	name  string
	build func(t *testing.T, query string) *http.Request
}

func publicationForms() []publication {
	return []publication{
		{"текст", func(t *testing.T, query string) *http.Request {
			r := post(t, publishTarget(chanPrivate, query), `{"n":1}`)
			r.Header.Set("Message-Expiry", "3600")
			return r
		}},
		{"protobuf", func(t *testing.T, query string) *http.Request {
			return postProto(t, binaryPublishTarget()+"&"+query,
				incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate))))
		}},
		{"GET", func(t *testing.T, query string) *http.Request {
			return get(t, publishTarget(chanPrivate, query))
		}},
	}
}

func (h *harness) stored(t *testing.T, clientID string) bool {
	t.Helper()
	last, err := h.core.LastID(t.Context(), h.tenantOf(t, clientID, ""), []channel.Ref{{Private: mustID(t, chanPrivate)}})
	require.NoErrorf(t, err, "история канала арендатора %q обязана читаться", clientID)
	return !last.IsZero()
}

type authCase struct {
	name  string
	query string
	host  string
	auth  string
	want  string

	reason tenant.RefusalReason
}

func publishAuthCases() []authCase {
	return []authCase{
		{name: "без учётных данных", query: "clientId=a", want: bodyWrongSignature, reason: tenant.ReasonNoPassword},
		{
			name: "Host basic-арендатора без учётных данных", host: "a.example",
			want: bodyWrongSignature, reason: tenant.ReasonNoPassword,
		},
		{
			name: "пароль соседа", query: "clientId=a", auth: basicAuth("portal-a", secretB),
			want: bodyWrongSignature, reason: tenant.ReasonWrongPassword,
		},
		{
			name: "пустой пароль", query: "clientId=a", auth: basicAuth("portal-a", ""),
			want: bodyWrongSignature, reason: tenant.ReasonNoPassword,
		},
		{
			name: "пустой логин", query: "clientId=a", auth: basicAuth("", secretA),
			want: bodyWrongSignature, reason: tenant.ReasonNoPassword,
		},
		{name: "чужой логин", auth: basicAuth("portal-x", secretA), want: bodyWrongClientID},
		{
			name: "логин в конфликте с clientId", query: "clientId=a", auth: basicAuth("portal-b", secretB),
			want: bodyWrongClientID,
		},
		{
			name: "неизвестный clientId с логином", query: "clientId=zzz", auth: basicAuth("portal-a", secretA),
			want: bodyWrongClientID,
		},
		{name: "отключённый по логину", auth: basicAuth("portal-off", secretOff), want: bodyWrongClientID},
	}
}

func TestPublishAuthGuardsEveryFormOfPublication(t *testing.T) {
	for _, form := range publicationForms() {
		for _, c := range publishAuthCases() {
			t.Run(form.name+"/"+c.name, func(t *testing.T) {
				spy := &metricsSpy{}
				h := newFullHarness(t, basicTenants(t), withMetrics(spy))
				r := form.build(t, c.query)
				if c.host != "" {
					r.Host = c.host
				}
				if c.auth != "" {
					r.Header.Set("Authorization", c.auth)
				}

				resp := h.do(r)

				assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "отказ защиты — HTTP 400")
				assert.Equalf(t, c.want, body(t, resp), "тело отказа — код и текст контракта")
				assert.Falsef(t, h.stored(t, "a"), "в арендатора portal-a ничего не опубликовано")
				assert.Falsef(t, h.stored(t, "b"), "в арендатора portal-b ничего не опубликовано")
				assert.Emptyf(t, spy.publicationRefusals(), "отказ защиты не попадает в счётчик отвергнутых публикаций")
				rejected, _ := spy.rejections()
				if c.reason == "" {
					assert.Equalf(t, []int{4036}, rejected, "4036 считает счётчик отказов определения арендатора")
					assert.Emptyf(t, spy.publishAuthRefusals(), "4036 — не отказ защиты: %v", spy.publishAuthRefusals())
					return
				}
				assert.Emptyf(t, rejected, "арендатор найден — отказа определения арендатора нет: %v", rejected)
				assert.Equalf(t, []authRefusal{{"portal-a", string(c.reason)}}, spy.publishAuthRefusals(),
					"отказ 4026 считается один раз — с найденным арендатором и причиной")
				assert.Equalf(t, 1, h.logs.count(msgPublishAuthRefused), "одна запись об отказе, лог: %v", h.logs.all())
			})
		}
	}
}

func TestPublishAuthAdmitsRightPasswordAndNetworkTenant(t *testing.T) {
	for _, form := range publicationForms() {
		for name, c := range map[string]struct {
			query, auth, tenant, other string
		}{
			"логин и пароль basic-арендатора": {"clientId=a", basicAuth("portal-a", secretA), "a", "b"},
			"network без учётных данных":      {"clientId=n", "", "n", "a"},
			"network с пустым логином":        {"clientId=n", basicAuth("", secretA), "n", "a"},
		} {
			t.Run(form.name+"/"+name, func(t *testing.T) {
				spy := &metricsSpy{}
				h := newFullHarness(t, basicTenants(t), withMetrics(spy))
				r := form.build(t, c.query)
				if c.auth != "" {
					r.Header.Set("Authorization", c.auth)
				}

				resp := h.do(r)

				text := body(t, resp)
				require.Equalf(t, http.StatusOK, resp.StatusCode, "верное предъявление проходит, тело: %q", text)
				if form.name == "GET" {
					assert.Equalf(t, `{"infos":[]}`, text, "GET отдаёт присутствие каналов")
				} else {
					assert.Truef(t, h.stored(t, c.tenant), "публикация дошла до арендатора %q", c.tenant)
				}
				assert.Falsef(t, h.stored(t, c.other), "соседний арендатор %q публикации не получил", c.other)
				assert.Emptyf(t, spy.publishAuthRefusals(), "отказов защиты нет")
			})
		}
	}
}

func TestLoginOutranksHostOfAnotherTenant(t *testing.T) {
	h := newFullHarness(t, basicTenants(t))
	r := post(t, publishTarget(chanPrivate), `{"n":1}`)
	r.Header.Set("Message-Expiry", "3600")
	r.Header.Set("Authorization", basicAuth("portal-b", secretB))
	r.Host = "a.example"

	resp := h.do(r)

	require.Equalf(t, http.StatusOK, status(t, resp), "публикация со своим логином принимается")
	assert.Truef(t, h.stored(t, "b"), "публикация ушла в арендатора логина")
	assert.Falsef(t, h.stored(t, "a"), "арендатор Host публикации не получил")
}

func TestSingleBasicTenantRefusesForeignLogin(t *testing.T) {
	single := func(o *tuning) {
		o.Tenants = testTenants(t, o.Limits, config.Tenant{
			ID: "portal-a", Key: testKey, Enabled: true, PublishAuth: config.PublishAuthBasic, PublishSecret: secretA,
		})
	}
	for _, c := range []struct {
		auth, want string
		status     int
	}{
		{basicAuth("portal-x", secretA), bodyWrongClientID, http.StatusBadRequest},
		{"", bodyWrongSignature, http.StatusBadRequest},
		{basicAuth("portal-a", secretB), bodyWrongSignature, http.StatusBadRequest},
		{basicAuth("portal-a", secretA), "", http.StatusOK},
	} {
		t.Run(fmt.Sprintf("Authorization %q", c.auth), func(t *testing.T) {
			h := newFullHarness(t, single)
			r := post(t, publishTarget(chanPrivate), `{"n":1}`)
			r.Header.Set("Message-Expiry", "3600")
			if c.auth != "" {
				r.Header.Set("Authorization", c.auth)
			}

			resp := h.do(r)

			assert.Equalf(t, c.status, resp.StatusCode, "статус ответа единственного basic-арендатора")
			assert.Equalf(t, c.want, body(t, resp), "тело ответа единственного basic-арендатора")
			assert.Equalf(t, c.status == http.StatusOK, h.stored(t, ""),
				"публикация записана, только если принята: пустое тело отличает 200 от 500 лишь вместе со статусом")
		})
	}
}

func TestSingleNetworkTenantIgnoresAuthorization(t *testing.T) {
	for _, auth := range []string{basicAuth("nginx-user", "nginx-password"), basicAuth("", ""), "Bearer token", "Basic !!!"} {
		t.Run(auth, func(t *testing.T) {
			h := newFullHarness(t)
			r := post(t, publishTarget(chanPrivate), `{"n":1}`)
			r.Header.Set("Message-Expiry", "3600")
			r.Header.Set("Authorization", auth)

			resp := h.do(r)

			require.Equalf(t, http.StatusOK, status(t, resp), "посторонний Authorization не мешает публикации")
			assert.Truef(t, h.stored(t, ""), "публикация дошла до единственного арендатора")
		})
	}
}

func TestBasicIsIgnoredOnUntrustedRoutes(t *testing.T) {
	h := newFullHarness(t, basicTenants(t))
	auth := basicAuth("portal-x", secretB)

	sub := get(t, subscribeTarget(t, chanPrivate, "clientId=a"))
	sub.Header.Set("Authorization", auth)
	assert.Equalf(t, http.StatusNotModified, status(t, h.do(sub)),
		"подписка арендатора clientId обслуживается и отвечает по таймауту")

	rest := postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic), "clientId=a"),
		incomingBatch(outgoing(`{"n":1}`, 0, publicReceiver(t, chanPublic))))
	rest.Header.Set("Authorization", auth)
	resp := h.do(rest)
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация /rest/ принимается, тело: %q", body(t, resp))
}

func TestPublishAuthTakesItsPlaceInOrder(t *testing.T) {
	small := func(o *tuning) { o.Limits.MaxPayload = 64 }
	for name, c := range map[string]struct {
		request func(t *testing.T) *http.Request
		status  int
		want    string
	}{
		"413 раньше 4026": {func(t *testing.T) *http.Request {
			return post(t, publishTarget(chanPrivate, "clientId=a"), strings.Repeat("x", 65))
		}, http.StatusRequestEntityTooLarge, ""},
		"4001 раньше 4026": {func(t *testing.T) *http.Request {
			return post(t, publishTarget(chanPrivate, "clientId=a", "token=v5"), `{"n":1}`)
		}, http.StatusBadRequest, "4001: Protocol v5 is not supported."},
		"4025 раньше 4026": {func(t *testing.T) *http.Request {
			return post(t, publishTarget(chanPrivate), `{"n":1}`)
		}, http.StatusBadRequest, "4025: Client Id is required."},
		"4036 раньше 4026": {func(t *testing.T) *http.Request {
			r := post(t, publishTarget(chanPrivate, "clientId=a"), `{"n":1}`)
			r.Header.Set("Authorization", basicAuth("portal-x", "чужой пароль"))
			return r
		}, http.StatusBadRequest, bodyWrongClientID},
		"4026 не читает тела без объявленной длины": {func(t *testing.T) *http.Request {
			r := chunked(post(t, publishTarget(chanPrivate, "clientId=a"), ""))
			r.Body = io.NopCloser(stalledBody{})
			return r
		}, http.StatusBadRequest, bodyWrongSignature},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t, small, basicTenants(t))

			resp := h.do(c.request(t))

			assert.Equalf(t, c.status, resp.StatusCode, "статус отказа")
			assert.Equalf(t, c.want, body(t, resp), "тело отказа")
		})
	}
}
