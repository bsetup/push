package transport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Свойство защиты публикации (ADR-0075) на любом заголовке Authorization,
// любой строке query (с signature= в ней) и любом clientId: обвязка маршрута
// pub либо отказывает кодом контракта до обработчика, либо пропускает в него
// запрос, чей арендатор назван предъявленными признаками и чьё право
// доказано. Пропущенный в basic-арендатора запрос несёт его логин и его
// секрет; signature= в запросе — первое значение по URLSearchParams.get;
// отказ 4026 считается ровно один раз с найденным арендатором и причиной из
// закрытого набора; секреты в журнал не попадают.
func FuzzPublishCredentials(f *testing.F) {
	for _, seed := range []struct{ auth, query, clientID string }{
		{basicAuth("portal-a", secretA), "signature=" + strings.Repeat("ab", 20), "a"},
		{basicAuth("portal-a", secretB), "signature=x&signature=y", "a"},
		{basicAuth("portal-x", secretA), "", ""},
		{basicAuth("", secretA), "signature=%41%zz", "n"},
		{basicAuth("portal-b", secretB), "clientId=a", ""},
		{basicAuth(secretA, "portal-a"), "", "b"},
		{"basic " + strings.TrimPrefix(basicAuth("portal-b", secretB), "Basic "), "", "b"},
		{basicAuth("portal-off", secretOff), "", "off"},
		{"Bearer token", "token=v5", "zzz"},
		{"Basic !!!", "signature", "a"},
		{"", "", ""},
	} {
		f.Add(seed.auth, seed.query, seed.clientID)
	}
	spy := &metricsSpy{}
	h := newFullHarness(f, basicTenants(f), withMetrics(spy))
	secrets := map[string]string{"portal-a": secretA, "portal-b": secretB}
	var reached *request
	pub := h.server.route(specPub, func(w http.ResponseWriter, rq *request) error {
		reached = rq
		writeText(w, http.StatusOK, "")
		return nil
	})

	f.Fuzz(func(t *testing.T, auth, query, clientID string) {
		target := "/bitrix/pub/?clientId=" + url.QueryEscape(clientID) + "&" + query
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/bitrix/pub/", strings.NewReader(`{"n":1}`))
		r.RequestURI, r.RemoteAddr = target, testPeerAddr
		r.Header.Set("Authorization", auth)
		reached = nil
		before := len(spy.publishAuthRefusals())
		rec := httptest.NewRecorder()

		pub.ServeHTTP(rec, r)

		refusals := spy.publishAuthRefusals()[before:]
		if log := fmt.Sprint(h.logs.all()); strings.Contains(log, secretA) || strings.Contains(log, secretB) {
			t.Fatalf("секрет публикации попал в журнал (Authorization %q): %s", auth, log)
		}
		if reached == nil {
			text := rec.Body.String()
			if !slices.Contains([]string{"4001: Protocol v5 is not supported.", "4025: Client Id is required.",
				bodyWrongClientID, bodyWrongSignature}, text) {
				t.Fatalf("отказ вне контракта: %d %q (Authorization %q, query %q)", rec.Code, text, auth, target)
			}
			if (text == bodyWrongSignature) != (len(refusals) == 1) || len(refusals) > 1 {
				t.Fatalf("отказ %q учтён метрикой защиты %d раз: %v", text, len(refusals), refusals)
			}
			if len(refusals) == 1 {
				if _, ok := secrets[refusals[0].tenant]; !ok || !slices.Contains(
					[]string{string(tenant.ReasonNoPassword), string(tenant.ReasonWrongPassword)}, refusals[0].reason) {
					t.Fatalf("метки отказа вне набора: %v", refusals[0])
				}
			}
			return
		}

		if len(refusals) != 0 {
			t.Fatalf("пропущенный запрос учтён отказом защиты: %v", refusals)
		}
		tn := reached.tenant
		user, password, ok := r.BasicAuth()
		if tn.PublishAuth == config.PublishAuthBasic && (!ok || user != tn.ID || password != secrets[tn.ID]) {
			t.Fatalf("в basic-арендатора %q пропущена публикация без его логина и секрета (Authorization %q)",
				tn.ID, auth)
		}
		if ok && user != "" && user != tn.ID {
			t.Fatalf("логин %q назвал арендатора, а пропущен запрос в %q", user, tn.ID)
		}
		if presented := reached.query.Get(paramClientID); presented != "" && presented != tn.ClientID {
			t.Fatalf("clientId %q назвал арендатора, а пропущен запрос в %q", presented, tn.ID)
		}
		if want, _ := whatwgGet(target, paramSignature); !sameText(reached.signature, want) {
			t.Fatalf("signature в запросе %q, у URLSearchParams.get — %q (query %q)", reached.signature, want, target)
		}
	})
}
