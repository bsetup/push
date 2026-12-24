package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sqlMain(source string) string {
	src := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = [\"tenants.d/*.toml\"]\ndsn = \"/tmp/t.db\"\n"
	if source != "" {
		src += "source = \"" + source + "\"\n"
	}
	return src
}

var sqlTenantFiles = []string{
	"tenants.d/broken.toml", "[[tenant]\n",
	"tenants.d/default.toml", "[[tenant]]\nid = \"default\"\nkey = \"\"\n",
}

func TestTenantFilesAreNotReadUnderSQLSource(t *testing.T) {
	for name, c := range map[string]struct {
		main string
		vars []string
	}{
		"source в файле":    {sqlMain(TenantSourceSQL), nil},
		"source окружением": {sqlMain(""), []string{"BSPUSH_TENANTS_SOURCE", TenantSourceSQL}},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout(append([]string{"config.toml", c.main}, sqlTenantFiles...)...)

			cfg, warnings, err := LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))

			require.NoErrorf(t, err, "файлы арендаторов при source = \"sql\" не разбираются: %v", err)
			assert.Emptyf(t, cfg.TenantList, "арендаторов файлов нет: %+v", cfg.TenantList)
			assert.Equalf(t, []string{mainFile}, cfg.Files(), "файлы арендаторов не прочитаны")
			require.Lenf(t, warnings, 1, "одно предупреждение о файлах арендаторов: %q", warnings)
			assert.Equalf(t, `файлы арендаторов не действуют при tenants.source = "sql": `+tenantsDir+"broken.toml, "+
				tenantsDir+"default.toml; уберите их или задайте [tenants] include = [] во фрагменте", warnings[0],
				"предупреждение называет файлы и выход")
		})
	}
}

func TestEmptyTenantsIncludeSilencesSQLSourceWarning(t *testing.T) {
	fsys := layout(append([]string{
		"config.toml", includeConfD + sqlMain(TenantSourceSQL),
		"conf.d/sql.toml", "[tenants]\ninclude = []\n",
	}, sqlTenantFiles...)...)

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "source = \"sql\" без файлов арендаторов: %v", err)
	assert.Emptyf(t, warnings, "файлов арендаторов нет — предупреждать не о чем: %q", warnings)
}

func TestTenantsIncludePatternErrorsApplyUnderSQLSource(t *testing.T) {
	main := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = [\"portals.toml\"]\nsource = \"sql\"\ndsn = \"/tmp/t.db\"\n"

	_, _, err := LoadFS(layout("config.toml", main), mainFile, noEnv, nil)

	require.Errorf(t, err, "буквальный файл арендаторов, которого нет, обязан отвергаться и при source = \"sql\"")
	assert.Containsf(t, err.Error(), `tenants.include "portals.toml": файла `+etcDir+"portals.toml нет",
		"отказ называет шаблон и путь: %v", err)
}

func TestTenantFilesAreReadUnderBothSource(t *testing.T) {
	fsys := layout("config.toml", sqlMain(TenantSourceBoth), "tenants.d/portals.toml", portal("portal-a"))

	cfg, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "файлы арендаторов при source = \"both\": %v", err)
	assert.Emptyf(t, warnings, "предупреждать не о чем: %q", warnings)
	assert.Equalf(t, []string{"portal-a"}, tenantIDs(cfg), "арендатор файла прочитан")
	assert.Equalf(t, tenantsDir+"portals.toml", tenantByID(t, cfg, "portal-a").Origin(), "арендатор помнит файл")
}

func TestEffectiveTenantsSourceDecidesTenantFiles(t *testing.T) {
	for name, c := range map[string]struct {
		main, fragment string
		vars           []string
		read           bool
	}{
		"sql в файле, both окружением": {sqlMain(TenantSourceSQL), "", []string{"BSPUSH_TENANTS_SOURCE", "both"}, true},
		"both в файле, sql окружением": {sqlMain(TenantSourceBoth), "", []string{"BSPUSH_TENANTS_SOURCE", "sql"}, false},
		"sql во фрагменте":             {sqlMain(TenantSourceBoth), "[tenants]\nsource = \"sql\"\n", nil, false},
		"both во фрагменте":            {sqlMain(TenantSourceSQL), "[tenants]\nsource = \"both\"\n", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", includeConfD+c.main, "conf.d/source.toml", c.fragment,
				"tenants.d/portals.toml", portal("portal-a"))

			cfg, _, err := LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))

			require.NoErrorf(t, err, "источник арендаторов из слоёв: %v", err)
			if c.read {
				assert.Equalf(t, []string{"portal-a"}, tenantIDs(cfg), "файлы арендаторов прочитаны")
			} else {
				assert.Emptyf(t, cfg.TenantList, "файлы арендаторов не прочитаны: %+v", cfg.TenantList)
			}
		})
	}
}

func TestInvalidTenantsSourceDoesNotReadTenantFiles(t *testing.T) {
	fsys := layout(append([]string{"config.toml", sqlMain("SQL")}, sqlTenantFiles...)...)

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "негодный источник арендаторов обязан отвергаться")
	assert.Containsf(t, err.Error(), `tenants.source = "SQL"`, "отказ называет источник: %v", err)
	assert.NotContainsf(t, err.Error(), "broken.toml", "файлы арендаторов не разбирались: %v", err)
}
