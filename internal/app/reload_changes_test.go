package app

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Способ защиты публикации — поле арендатора, с которым работает реестр
// (ADR-0075): его объявление перечитывание называет изменением арендатора,
// как смену ключа.
func TestHangupReportsPublishAuthChange(t *testing.T) {
	undeclared := strings.Replace(portalFile("a"), "publish_auth = \"network\"\n", "", 1)
	p := startReloadable(t, nil, "config.toml", reloadMain, "tenants.d/a.toml", undeclared)
	p.write("tenants.d/a.toml", portalFile("a"))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, []string{"a"}, stringsOf(rec["changed"]), "арендатор с объявленным способом — изменён")
}

// Секрет публикации и путь его файла — тоже поля арендатора: смена любого из
// них — изменение, а значение в список не попадает, только id (NFR-22).
// basic до шага 5 плана отвергает валидатор, и перечитыванием такую смену
// не провести — список изменений сверяется напрямую.
func TestTenantChangesSeePublishFields(t *testing.T) {
	const secret = "publish-secret-of-portal-a.0123456789"
	before := config.Tenant{ID: "a", Key: "k", PublishAuth: config.PublishAuthBasic, PublishSecret: secret}
	for name, edit := range map[string]func(*config.Tenant){
		"способ":             func(t *config.Tenant) { t.PublishAuth = config.PublishAuthNetwork },
		"секрет":             func(t *config.Tenant) { t.PublishSecret = secret + "-new" },
		"путь файла секрета": func(t *config.Tenant) { t.PublishSecretFile = "/run/secrets/a" },
	} {
		t.Run(name, func(t *testing.T) {
			after := before
			edit(&after)

			added, removed, changed := tenantChanges([]config.Tenant{before}, []config.Tenant{after})

			assert.Emptyf(t, added, "добавленных нет: %v", added)
			assert.Emptyf(t, removed, "удалённых нет: %v", removed)
			assert.Equalf(t, []string{"a"}, changed, "смена поля «%s» — изменение арендатора", name)
		})
	}
}
