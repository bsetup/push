package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Арендаторы только явные (ADR-0067): конфигурация без [[tenant]] при
// tenants.source = "config" — отказ при старте, и отказ говорит, как
// арендатора объявить. Переменные арендатора без [[tenant]] в файле его не
// заводят (ADR-0066). Без [[tenant]] при source ∈ {sql, both} арендаторов даёт
// таблица — её пустоту отвергает реестр при старте, а не разбор.
func TestNoTenantsRefusesToStart(t *testing.T) {
	for name, getenv := range map[string]func(string) (string, bool){
		"без окружения":                    noEnv,
		"с ключом арендатора из окружения": env("BSPUSH_TENANT_DEFAULT_KEY", key32),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte("[store]\ndsn = \"/tmp/s.db\"\n"), getenv)

			require.Errorf(t, err, "конфигурация без [[tenant]] обязана отвергаться")
			for _, want := range []string{"не задан ни один арендатор", "[[tenant]] с id и key", "BSPUSH_TENANT_<ID>_KEY",
				"ADR-0067"} {
				assert.Containsf(t, err.Error(), want, "отказ обязан называть причину и выход: %v", err)
			}
		})
	}

	for _, source := range []string{TenantSourceSQL, TenantSourceBoth} {
		t.Run("tenants.source = "+source, func(t *testing.T) {
			src := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"" + source + "\"\ndsn = \"/tmp/t.db\"\n"

			cfg, _, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "при source = %q арендаторов даёт таблица: %v", source, err)
			assert.Emptyf(t, cfg.TenantList, "арендаторов в файле нет: %+v", cfg.TenantList)
		})
	}
}

// Общего ключа подписи нет: ключ у каждого арендатора свой (ADR-0067).
// security.key в файле — неизвестный ключ, отказ строгого разбора, а не
// второй способ задать ключ; переменная BSPUSH_SECURITY_KEY не соответствует
// ни одному ключу — она не действует, и оператор узнаёт об этом
// предупреждением, в том числе рядом с отказом.
func TestSecurityKeyIsUnknownKey(t *testing.T) {
	_, _, err := Parse([]byte(oneTenant+"[security]\nkey = \"k\"\n[store]\ndsn = \"/tmp/s.db\"\n"), noEnv)

	require.Errorf(t, err, "security.key обязан отвергаться")
	assert.Containsf(t, err.Error(), "неизвестные ключи в конфигурации: security.key",
		"отказ обязан называть ключ: %v", err)

	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoErrorf(t, os.WriteFile(path, []byte("[store]\ndsn = \"/tmp/s.db\"\n"+defaultTenant(key32)), 0o600),
		"конфигурация записывается")
	t.Setenv("BSPUSH_SECURITY_KEY", "ключ-из-окружения-длиннее-тридцати-двух-байт")

	cfg, warnings, err := Load(path)

	require.NoErrorf(t, err, "переменная без ключа конфигурации не ломает разбор")
	assert.Truef(t, hasWarning(warnings, "переменная окружения BSPUSH_SECURITY_KEY не соответствует ни одному ключу"),
		"BSPUSH_SECURITY_KEY не действует, и предупреждение говорит об этом: %q", warnings)
	require.Lenf(t, cfg.TenantList, 1, "арендатор из файла")
	assert.Equalf(t, key32, cfg.TenantList[0].Key, "ключ арендатора — из файла, переменная его не перекрывает")

	require.NoErrorf(t, os.WriteFile(path, []byte("[store]\ndsn = \"/tmp/s.db\"\n"), 0o600), "конфигурация записывается")

	_, warnings, err = Load(path)

	require.Errorf(t, err, "BSPUSH_SECURITY_KEY арендатора не заводит")
	assert.Containsf(t, err.Error(), "не задан ни один арендатор", "отказ называет причину: %v", err)
	assert.Truef(t, hasWarning(warnings, "BSPUSH_SECURITY_KEY не соответствует"),
		"предупреждение о переменной приходит и вместе с отказом: %q", warnings)
}
