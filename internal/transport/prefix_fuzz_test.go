package transport

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"bsetup-push/internal/config"
)

// Свойство среза префикса (ADR-0078, п. 7) на любом request-target, который
// роутер доводит до среза — разобранном и каноническом: срезается только тот
// запрос, что прежде не совпадал ни с одной записью и не был путём апгрейда
// (то есть получал 404 или сырой 400); остаток каноничен; query до и после
// среза читается одинаково; срезано ровно /<сегмент>, и сегмент — арендатор.
func FuzzPrefixStrip(f *testing.F) {
	for _, seed := range []string{
		"/portal-a/bitrix/pub/?CHANNEL_ID=x",
		"/portal-a/bitrix/subws/?a=1?b=/c/",
		"/portal-a",
		"/portal-a?clientId=a",
		"/portal-a?x=/bitrix/pub/",
		"/portal-a/",
		"/portal-a/portal-b/bitrix/sub/",
		"/portal-off/bitrix/rest/",
		"/Portal-A/bitrix/pub/",
		"/bitrix/pub/?CHANNEL_ID=x",
		"/bitrix/subws/",
		"/",
		"*",
	} {
		f.Add(seed)
	}
	h := newFullHarness(f, prefixTenants(f))
	rt, ok := h.handler.(*router)
	if !ok {
		f.Fatalf("обработчик слушателя — не роутер: %T", h.handler)
	}

	f.Fuzz(func(t *testing.T, target string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RequestURI = target
		if reason, _ := unparsable(r); reason != "" || nonCanonical(r) != "" {
			return // до среза такой запрос не доходит
		}

		stripped := rt.strip(r)
		segment := tenantPrefix(stripped)
		if segment == "" {
			if stripped.RequestURI != target {
				t.Fatalf("без сегмента в контексте request-target изменён: %q → %q", target, stripped.RequestURI)
			}
			return
		}

		if !rt.known(segment) {
			t.Fatalf("срезан сегмент %q, которого нет среди арендаторов (%q)", segment, target)
		}
		if "/"+segment+stripped.RequestURI != target {
			t.Fatalf("срезано не ровно /%s: %q → %q", segment, target, stripped.RequestURI)
		}
		for _, e := range rt.entries {
			if strings.HasPrefix(target, e.path) {
				t.Fatalf("срезан запрос %q, совпадавший с записью %q", target, e.path)
			}
		}
		if rawPath(r) == rt.upgradePath {
			t.Fatalf("срезан запрос на путь апгрейда %q", target)
		}
		path, _, _ := strings.Cut(stripped.RequestURI, "?")
		if err := config.CheckPath(path); err != nil {
			t.Fatalf("остаток %q запроса %q неканоничен: %v", stripped.RequestURI, target, err)
		}
		if before, after := searchParams(r), searchParams(stripped); !reflect.DeepEqual(before, after) {
			t.Fatalf("query запроса %q прочитан иначе после среза: %v → %v", target, before, after)
		}
	})
}
