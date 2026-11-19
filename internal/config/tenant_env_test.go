package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tenantPair — два арендатора в порядке файла, со способом защиты публикации
// у каждого (FR-62); id подставляет тест.
func tenantPair(first, second string) []byte {
	return []byte("[store]\ndsn = \"x.db\"\n" +
		"[[tenant]]\nid = \"" + first + "\"\nkey = \"key-of-" + first + "\"\nhosts = [\"" + first + ".example\"]\n" +
		"publish_auth = \"network\"\n" +
		"[[tenant]]\nid = \"" + second + "\"\nkey = \"key-of-" + second + "\"\nhosts = [\"" + second + ".example\"]\n" +
		"publish_auth = \"network\"\n")
}

// tenantByID — арендатор итоговой конфигурации по id.
func tenantByID(t *testing.T, cfg Config, id string) Tenant {
	t.Helper()
	for _, tn := range cfg.TenantList {
		if tn.ID == id {
			return tn
		}
	}
	require.Failf(t, "арендатора нет", "в конфигурации нет арендатора %q: %+v", id, cfg.TenantList)
	return Tenant{}
}

// Переменная находит арендатора по id в верхнем регистре, а не по месту в
// файле: переставленные в файле арендаторы получают те же значения, и ключ
// одного портала не уезжает к другому (ADR-0066). Действуют все поля, кроме
// id, и лимиты.
func TestTenantEnvAddressesTenantByUpperID(t *testing.T) {
	vars := env(
		"BSPUSH_TENANT_BETA_NAME", "Портал Б",
		"BSPUSH_TENANT_BETA_KEY", "key-from-env",
		"BSPUSH_TENANT_BETA_ALGO", "sha256",
		"BSPUSH_TENANT_BETA_HOSTS", "b1.example,b2.example",
		"BSPUSH_TENANT_BETA_CLIENT_ID", "client-b",
		"BSPUSH_TENANT_BETA_ENABLED", "false",
		"BSPUSH_TENANT_BETA_LIMITS_MAX_PAYLOAD", "512",
		"BSPUSH_TENANT_BETA_LIMITS_MESSAGE_TTL", "2h",
	)
	for name, src := range map[string][]byte{
		"beta вторым": tenantPair("alpha", "beta"),
		"beta первым": tenantPair("beta", "alpha"),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := Parse(src, vars)
			require.NoErrorf(t, err, "конфигурация с переменными арендатора beta обязана разбираться: %v", err)

			b := tenantByID(t, cfg, "beta")
			assert.Equalf(t, "Портал Б", b.Name, "BSPUSH_TENANT_BETA_NAME")
			assert.Equalf(t, "key-from-env", b.Key, "BSPUSH_TENANT_BETA_KEY сильнее файла")
			assert.Equalf(t, "sha256", b.Algo, "BSPUSH_TENANT_BETA_ALGO")
			assert.Equalf(t, []string{"b1.example", "b2.example"}, b.Hosts, "BSPUSH_TENANT_BETA_HOSTS")
			assert.Equalf(t, "client-b", b.ClientID, "BSPUSH_TENANT_BETA_CLIENT_ID")
			assert.Falsef(t, b.Enabled, "BSPUSH_TENANT_BETA_ENABLED")
			assert.Equalf(t, 512, b.Limits.MaxPayload, "BSPUSH_TENANT_BETA_LIMITS_MAX_PAYLOAD")
			assert.Equalf(t, 2*time.Hour, b.Limits.MessageTTL.Duration(), "BSPUSH_TENANT_BETA_LIMITS_MESSAGE_TTL")

			a := tenantByID(t, cfg, "alpha")
			assert.Equalf(t, "key-of-alpha", a.Key, "переменные beta не трогают alpha, где бы он ни стоял в файле")
			assert.Equalf(t, []string{"alpha.example"}, a.Hosts, "хосты alpha — из файла")
			assert.Equalf(t, defaults().Limits.MaxPayload, a.Limits.MaxPayload, "лимит alpha — общий")
		})
	}

	cfg, _, err := Parse(tenantPair("alpha", "beta"), env("BSPUSH_TENANT_beta_KEY", "lower-case-name"))
	require.NoErrorf(t, err, "конфигурация разбирается: %v", err)
	assert.Equalf(t, "key-of-beta", tenantByID(t, cfg, "beta").Key,
		"имя переменной — в верхнем регистре: BSPUSH_TENANT_beta_KEY не действует")
}

// В имени переменной «.» и «-» id становятся «_», буквы — заглавными, в
// том числе не латинские.
func TestTenantEnvMapsDotsAndDashesToUnderscore(t *testing.T) {
	cases := map[string]string{
		"portal-a.example.ru": "BSPUSH_TENANT_PORTAL_A_EXAMPLE_RU_KEY",
		"Shop_2":              "BSPUSH_TENANT_SHOP_2_KEY",
		"1c-bitrix":           "BSPUSH_TENANT_1C_BITRIX_KEY",
		"портал.б":            "BSPUSH_TENANT_ПОРТАЛ_Б_KEY",
	}
	for id, name := range cases {
		t.Run(id, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"" + id + "\"\nkey = \"from-file\"\n"

			cfg, _, err := Parse([]byte(src), env(name, "from-env"))

			require.NoErrorf(t, err, "арендатор %q разбирается: %v", id, err)
			assert.Equalf(t, "from-env", cfg.TenantList[0].Key, "ключ арендатора %q задаёт переменная %s", id, name)
		})
	}
}

// clashMark — общая часть отказа о совпавшем имени переменной.
const clashMark = "дают одно имя переменной"

// Два арендатора, у которых совпало имя хотя бы одной переменной, отвергаются:
// переменная задала бы значение обоим. Отказ называет оба id и переменную
// (ключ подписи, если совпал и он) и называет пару один раз, сколько бы имён
// у неё ни совпало.
func TestTenantEnvNameCollisionIsRefused(t *testing.T) {
	cases := []struct{ first, second, variable string }{
		{"portal-a", "portal_a", "BSPUSH_TENANT_PORTAL_A_KEY"},
		{"portal.a", "portal-a", "BSPUSH_TENANT_PORTAL_A_KEY"},
		{"Portal", "portal", "BSPUSH_TENANT_PORTAL_KEY"},
		{"x", "x_limits_rate_limit", "BSPUSH_TENANT_X_LIMITS_RATE_LIMIT_ENABLED"},
		{"x_limits_rate_limit", "x", "BSPUSH_TENANT_X_LIMITS_RATE_LIMIT_ENABLED"},
	}
	for _, c := range cases {
		t.Run(c.first+" и "+c.second, func(t *testing.T) {
			_, _, err := Parse(tenantPair(c.first, c.second), noEnv)

			require.Errorf(t, err, "арендаторы %q и %q с общей переменной обязаны отвергаться", c.first, c.second)
			want := `арендатор "` + c.first + `" и арендатор "` + c.second + `" ` + clashMark + ` окружения ` +
				c.variable
			assert.Containsf(t, err.Error(), want, "отказ обязан называть оба id и переменную: %v", err)
			assert.Equalf(t, 1, strings.Count(err.Error(), clashMark),
				"пара %q и %q называется один раз, а не на каждое совпавшее имя: %v", c.first, c.second, err)
		})
	}

	_, _, err := Parse(tenantPair("x", "x_limits"), noEnv)
	assert.NoErrorf(t, err, "x и x_limits не дают общих переменных и принимаются: %v", err)
}

// Совпадение имён проверяется только у арендаторов, которых окружение
// адресует: одинаковые id — свой отказ, а у негодных id (-a и _a дали бы
// BSPUSH_TENANT__A_*) переменных нет.
func TestTenantEnvCollisionIgnoresDuplicateAndInvalidIDs(t *testing.T) {
	_, _, err := Parse(tenantPair("a", "a"), noEnv)
	require.Errorf(t, err, "одинаковые id обязаны отвергаться")
	assert.Containsf(t, err.Error(), `два арендатора с одинаковым id = "a"`, "отказ о дубле id: %v", err)
	assert.NotContainsf(t, err.Error(), clashMark, "дубль id — не совпадение имён переменных: %v", err)

	_, _, err = Parse(tenantPair("-a", "_a"), noEnv)
	require.Errorf(t, err, "негодные id обязаны отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "-a": в id допустимы`, "отказ о негодном id: %v", err)
	assert.NotContainsf(t, err.Error(), clashMark, "у негодных id переменных нет и совпадать нечему: %v", err)
}

// Арендатору с негодным id окружение не адресует ничего: переменная из его id
// не действует и получает предупреждение, а не молча задаёт ключ.
func TestTenantWithInvalidIDHasNoEnvVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"-a\"\nkey = \"\"\n"), 0o600))
	t.Setenv("BSPUSH_TENANT__A_KEY", "key-from-env")

	_, warnings, err := Load(path)

	require.Errorf(t, err, "арендатор с негодным id обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "-a": key: ключ подписи пуст — задайте key или key_file в файле:`,
		"BSPUSH_TENANT__A_KEY не задаёт ключ арендатору с негодным id: %v", err)
	assert.Truef(t, hasWarning(warnings, "переменная окружения BSPUSH_TENANT__A_KEY не соответствует"),
		"переменная негодного id не действует и обязана получить предупреждение: %q", warnings)
}

// Переменная с id, которого в конфигурации нет, не действует, и Load
// предупреждает о ней, как об опечатке: окружение арендатора не заводит.
func TestTenantEnvForUnknownIDIsWarned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, tenantPair("alpha", "beta"), 0o600))
	t.Setenv("BSPUSH_TENANT_GAMMA_KEY", "key-of-gamma")
	t.Setenv("BSPUSH_TENANT_0_KEY", "key-by-position")
	t.Setenv("BSPUSH_TENANT_ALPHA_ID", "renamed")
	t.Setenv("BSPUSH_TENANT_BETA_LIMITS_MAX_PAYLOAD", "512")

	cfg, warnings, err := Load(path)

	require.NoErrorf(t, err, "конфигурация разбирается: %v", err)
	for _, unknown := range []string{"BSPUSH_TENANT_GAMMA_KEY", "BSPUSH_TENANT_0_KEY"} {
		assert.Truef(t, hasWarning(warnings, "переменная окружения "+unknown+" не соответствует"),
			"%s не адресует ни одного арендатора и обязана получить предупреждение: %q", unknown, warnings)
	}
	assert.Truef(t, hasWarning(warnings, "BSPUSH_TENANT_ALPHA_ID не соответствует ни одному ключу конфигурации и "+
		"не действует: id арендатора окружением не переопределяется"),
		"id существующего арендатора окружением не меняется, и предупреждение говорит об этом: %q", warnings)
	assert.Falsef(t, hasWarning(warnings, "BSPUSH_TENANT_BETA_LIMITS_MAX_PAYLOAD "),
		"переменная арендатора beta известна: %q", warnings)
	assert.Equalf(t, "key-of-alpha", tenantByID(t, cfg, "alpha").Key, "порядковый номер арендатора не адресует")
	assert.Equalf(t, 512, tenantByID(t, cfg, "beta").Limits.MaxPayload, "известная переменная действует")
}

// Окружение не создаёт арендатора: переменные несуществующего id не
// прибавляют элемента [[tenant]], а id существующего не меняют, потому что по
// нему переменная арендатора и находит.
func TestTenantEnvDoesNotCreateTenant(t *testing.T) {
	ghost := env(
		"BSPUSH_TENANT_GHOST_KEY", "key-of-ghost",
		"BSPUSH_TENANT_GHOST_HOSTS", "ghost.example",
		"BSPUSH_TENANT_GHOST_ENABLED", "true",
		"BSPUSH_TENANT_ALPHA_ID", "ghost",
	)

	cfg, _, err := Parse(tenantPair("alpha", "beta"), ghost)
	require.NoErrorf(t, err, "конфигурация с двумя арендаторами разбирается: %v", err)
	require.Lenf(t, cfg.TenantList, 2, "арендаторов ровно столько, сколько в файле: %+v", cfg.TenantList)
	assert.Equalf(t, "alpha", cfg.TenantList[0].ID, "BSPUSH_TENANT_ALPHA_ID не переименовывает арендатора")
	assert.Equalf(t, "beta", cfg.TenantList[1].ID, "второй арендатор — из файла")

	_, _, err = Parse([]byte("[store]\ndsn = \"x.db\"\n"), ghost)
	require.Errorf(t, err, "переменные арендатора без [[tenant]] в файле арендатора не заводят — конфигурация "+
		"без арендаторов отвергается (ADR-0067)")
	assert.Containsf(t, err.Error(), "не задан ни один арендатор", "отказ называет причину: %v", err)
}
