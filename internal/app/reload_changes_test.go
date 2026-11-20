package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// Секрет публикации и путь его файла тоже поля арендатора: смена любого из
// них, как и смена способа, — изменение арендатора. В список изменённых и в
// журнал попадает только id, значения нет (NFR-22).
func TestHangupReportsPublishSecretChange(t *testing.T) {
	const secret = "publish-secret-of-portal-a.0123456789"
	basic := func(extra string) string {
		return strings.Replace(portalFile("a"), "publish_auth = \"network\"\n", "publish_auth = \"basic\"\n"+extra, 1)
	}
	for name, edit := range map[string]func(p *reloadable) string{
		"способ": func(*reloadable) string { return portalFile("a") },
		"секрет": func(*reloadable) string {
			return basic("publish_secret = \"" + secret + "-new\"\n")
		},
		"путь файла секрета": func(p *reloadable) string {
			p.write("secrets/a", secret+"\n")
			return basic("publish_secret_file = \"" + filepath.ToSlash(filepath.Join(p.root, "secrets", "a")) + "\"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := startReloadable(t, nil, "config.toml", reloadMain,
				"tenants.d/a.toml", basic("publish_secret = \""+secret+"\"\n"), "tenants.d/b.toml", portalFile("b"))
			p.write("tenants.d/a.toml", edit(p))

			rec := p.hangup()

			require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
			assert.Equalf(t, []string{"a"}, stringsOf(rec["changed"]), "смена поля «%s» — изменение арендатора", name)
			assert.NotContainsf(t, p.out.String(), secret, "секрета в журнале нет")
		})
	}
}
