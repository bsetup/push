package tenant

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Однопортальная установка — один явный арендатор (ADR-0067), как в пресетах:
// ему достаётся запрос без префикса пути и логина Basic с любыми clientId и
// Host, и коды 4025 и 4036 на таком запросе не возникают (FR-42,
// site/content/docs/compatibility/requests.md §4.4). Ключ приходит из окружения по id арендатора,
// лимиты — общие [limits].
func TestSingleExplicitTenantResolvesAnyRequest(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"

[limits]
max_payload = 777

[[tenant]]
id = "default"
key = ""
`
	getenv := func(name string) (string, bool) {
		if name == "BSPUSH_TENANT_DEFAULT_KEY" {
			return regKey, true
		}
		return "", false
	}
	cfg, _, err := config.Parse([]byte(src), getenv)
	require.NoErrorf(t, err, "однопортальная конфигурация с ключом из окружения обязана разбираться")
	r := FromConfig(cfg)
	require.NoErrorf(t, r.Reload(t.Context()), "реестр с единственным арендатором обязан загружаться")

	for _, probe := range [][2]string{
		{"", ""},
		{"чужой-clientId", ""},
		{"", "unknown.example.org"},
		{"чужой-clientId", "unknown.example.org"},
	} {
		got, err := r.Resolve(t.Context(), Selector{ClientID: probe[0], Host: probe[1]})

		require.NoErrorf(t, err, "clientID=%q host=%q: единственный арендатор обязан резолвиться всегда", probe[0], probe[1])
		assert.Equalf(t, "default", got.ID, "разрешиться обязан единственный арендатор")
		assert.Truef(t, got.Enabled, "арендатор из [[tenant]] включён по умолчанию")
		assert.Equalf(t, 777, got.Limits.MaxPayload, "арендатор без своих лимитов наследует общие [limits]")
		_, err = got.Verifier().ParseChannelID(regPriv+"."+regSigPriv, true)
		assert.NoErrorf(t, err, "ключ из BSPUSH_TENANT_DEFAULT_KEY обязан проверять подписи портала")
	}
}
