package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const limitsMain = tenantsMain + "[limits]\nmax_payload = 4096\nmessage_ttl = \"2h\"\n" + "[[tenant]]\nid = \"main\"\nkey = \"" +
	key32 + "\"\nhosts = [\"main.example\"]\npublish_auth = \"network\"\n"

func TestTenantFileLimitsAreInherited(t *testing.T) {
	fsys := layout("config.toml", limitsMain,
		"tenants.d/a.toml", portal("a")+"[tenant.limits]\nmax_messages_per_request = 7\n"+portal("b"))

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "лимиты арендаторов файла: %v", err)
	a, b := tenantByID(t, cfg, "a"), tenantByID(t, cfg, "b")
	assert.Equalf(t, 7, a.Limits.MaxMessagesPerRequest, "собственный лимит арендатора файла")
	assert.Equalf(t, 4096, a.Limits.MaxPayload, "унаследованный max_payload основного файла")
	assert.Equalf(t, 2*time.Hour, b.Limits.MessageTTL.Duration(), "сосед по файлу наследует общий срок")
	assert.Equalf(t, 100, b.Limits.MaxMessagesPerRequest, "сосед по файлу чужого лимита не получает")
}

func TestTenantFileLimitViolationsNameTheFile(t *testing.T) {
	for name, c := range map[string]struct{ limits, want string }{
		"срок больше общего": {"message_ttl = \"3h\"\n", ": limits.message_ttl = 3h0m0s больше общего"},
		"ключ процесса":      {"channel_ttl = \"1h\"\n", ": limits.channel_ttl: срок задаётся только общей секцией"},
		"предел соединений":  {"max_connections = 5\n", ": limits.max_connections: предел соединений задаётся только"},
		"собственный ноль":   {"max_conn_per_channel = 0\n", ": limits.max_conn_per_channel = 0"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", limitsMain,
				"tenants.d/a.toml", portal("a")+portal("c")+"[tenant.limits]\n"+c.limits+portal("d"))

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "нарушение правил лимитов арендатором файла обязано отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "c" (`+tenantsDir+"a.toml)"+c.want, "отказ называет файл: %v", err)
			for _, other := range []string{`арендатор "a"`, `арендатор "d"`, `арендатор "main"`} {
				assert.NotContainsf(t, err.Error(), other, "чужой лимит соседу не достаётся: %v", err)
			}
		})
	}
}

func TestTenantFileKeepsEveryValueForm(t *testing.T) {
	mainTenant := portal("main") + "[tenant.limits]\nmax_messages_per_request = 9\n"
	fileA := "[[tenant]]\nid = 'portal-a'\nkey = \"" + key32 + "\"\nname = '''Портал\n\"А\"'''\nhosts = []\n" +
		"publish_auth = 'network'\nlimits = { max_payload = 0x400, message_ttl = '1h' }\n"
	fileB := "[[tenant]]\nid = \"portal-b\"\nkey = '''" + key32 + "'''\nenabled = false\n" +
		"client_id = \"c\\\\d\\t\"\nhosts = ['b.example']\npublish_auth = \"\"\"network\"\"\"\n" +
		"[tenant.limits]\nrate_limit_sub_rps = 0o17\n"
	want, _, err := Parse([]byte(valueForms+mainTenant+fileA+fileB), noEnv)
	require.NoErrorf(t, err, "формы значений одним файлом разбираются: %v", err)
	fsys := layout(
		"config.toml", valueForms+"[tenants]\ninclude = [\"tenants.d/*.toml\"]\n"+mainTenant,
		"tenants.d/a.toml", fileA,
		"tenants.d/b.toml", fileB,
	)

	got, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "формы значений в файлах арендаторов: %v", err)
	assert.Equalf(t, want, withoutLayers(got), "арендаторы из файлов расходятся с теми же арендаторами одним файлом")
}
