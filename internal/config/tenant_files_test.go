package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tenantsMain = "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = [\"tenants.d/*.toml\"]\n"

const tenantsDir = etcDir + "tenants.d/"

func portal(id string) string {
	return undeclaredPortal(id) + "publish_auth = \"network\"\n"
}

func undeclaredPortal(id string) string {
	return "[[tenant]]\nid = \"" + id + "\"\nkey = \"" + key32 + "\"\nhosts = [\"" + id + ".example\"]\n"
}

func tenantIDs(cfg Config) []string {
	ids := make([]string, 0, len(cfg.TenantList))
	for _, tn := range cfg.TenantList {
		ids = append(ids, tn.ID)
	}
	return ids
}

func TestTenantFilesAcceptAnyNameAndSeveralTenants(t *testing.T) {
	fsys := layout(
		"config.toml", tenantsMain,
		"tenants.d/portals.toml", portal("portal-a")+portal("portal-b"),
		"tenants.d/Магазин на углу.toml", portal("shop"),
	)

	cfg, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "файлы арендаторов с любыми именами: %v", err)
	assert.Emptyf(t, warnings, "предупреждать не о чем: %q", warnings)
	assert.ElementsMatchf(t, []string{"portal-a", "portal-b", "shop"}, tenantIDs(cfg),
		"арендаторы обоих файлов, по id из [[tenant]], а не из имени файла")
	assert.Equalf(t, tenantsDir+"portals.toml", tenantByID(t, cfg, "portal-b").Origin(),
		"второй арендатор файла помнит свой файл")
	assert.Equalf(t, tenantsDir+"Магазин на углу.toml", tenantByID(t, cfg, "shop").Origin(),
		"арендатор помнит свой файл")
	assert.Equalf(t, []string{"portal-a.example"}, tenantByID(t, cfg, "portal-a").Hosts, "поля арендатора из файла")
	assert.Equalf(t, []string{"tenants.d/*.toml"}, cfg.Tenants.Include, "tenants.include, как записан")
	assert.Equalf(t, []string{mainFile, tenantsDir + "portals.toml", tenantsDir + "Магазин на углу.toml"},
		cfg.Files(), "файлы арендаторов — среди прочитанных, по возрастанию имени")
}

func TestTenantFilesConcatenateInLexicalOrder(t *testing.T) {
	broken := "[server]\nmode = \"cluster\"\n"
	fsys := layout(
		"config.toml", "[store]\ndsn = \"/tmp/s.db\"\n"+
			"[tenants]\ninclude = [\"tenants.d/*.toml\", \"extra.d/*.toml\"]\n"+portal("main"),
		"tenants.d/2-a.toml", portal("a"),
		"tenants.d/10-b.toml", portal("b2")+portal("b1"),
		"tenants.d/.hidden.toml", broken,
		"tenants.d/2-a.toml.dpkg-old", broken,
		"extra.d/00-x.toml", portal("x"),
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "основной файл и файлы двух шаблонов: %v", err)
	assert.Equalf(t, []string{"main", "b2", "b1", "a", "x"}, tenantIDs(cfg),
		"основной файл, затем 10-b раньше 2-a, затем второй шаблон; внутри файла — порядок файла")
	assert.Equalf(t, mainFile, tenantByID(t, cfg, "main").Origin(), "арендатор основного файла помнит основной файл")
	assert.Equalf(t, etcDir+"extra.d/00-x.toml", tenantByID(t, cfg, "x").Origin(), "арендатор второго шаблона")
	assert.Equalf(t, []string{
		mainFile, tenantsDir + "10-b.toml", tenantsDir + "2-a.toml", etcDir + "extra.d/00-x.toml",
	}, cfg.Files(), "прочитанные файлы по порядку")
}

func TestTenantFileWithoutTenantsAddsNone(t *testing.T) {
	for name, file := range map[string]string{
		"пустой файл":          "",
		"одни комментарии":     "# портал выведен из работы\n# [[tenant]]\n# id = \"old\"\n",
		"пустой массив tenant": "tenant = []\n",
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain+portal("main"), "tenants.d/old.toml", file)

			cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.NoErrorf(t, err, "файл арендаторов без [[tenant]] не отказ: %v", err)
			assert.Equalf(t, []string{"main"}, tenantIDs(cfg), "арендаторов файл не добавляет")
			assert.Equalf(t, []string{mainFile, tenantsDir + "old.toml"}, cfg.Files(), "файл прочитан")
		})
	}
}

func TestTenantFileWithoutIDIsRefused(t *testing.T) {
	for name, id := range map[string]string{"ключа id нет": "", "id — пустая строка": "id = \"\"\n"} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain,
				"tenants.d/portals.toml", portal("a")+"[[tenant]]\n"+id+"key = \""+key32+"\"\nhosts = [\" \"]\n")

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "арендатор без id в файле арендаторов обязан отвергаться")
			msg := err.Error()
			assert.Containsf(t, msg, tenantsDir+"portals.toml: у арендатора не задан id", "отказ называет файл: %v", msg)
			assert.Containsf(t, msg, "арендатор без id ("+tenantsDir+"portals.toml): пустая запись в hosts",
				"прочие нарушения арендатора без id называют файл: %v", msg)
			assert.NotContainsf(t, msg, "BSPUSH_TENANT_", "у арендатора без id переменных нет: %v", msg)
		})
	}
}

func TestTenantFileWithNonTenantKeysIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ extra, want string }{
		"таблица":     {"[limits]\nmax_payload = 2048\n", "а здесь ещё limits"},
		"две таблицы": {"[server]\nmode = \"single\"\n[log]\nlevel = \"debug\"\n", "а здесь ещё log, server"},
		"include":     {"include = [\"more.d/*.toml\"]\n", "а здесь ещё include"},
		"[tenants]":   {"[tenants]\ninclude = [\"more.d/*.toml\"]\n", "а здесь ещё tenants"},
		"таблица среди арендаторов": {"[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "\"\n[store]\ndsn = \"/tmp/x.db\"\n",
			"а здесь ещё store"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain, "tenants.d/a.toml", c.extra+portal("a"))

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "ключ вне [[tenant]] в файле арендаторов обязан отвергаться")
			assert.Containsf(t, err.Error(), tenantsDir+"a.toml: в файле арендаторов допустим только [[tenant]]",
				"отказ называет файл: %v", err)
			assert.Containsf(t, err.Error(), c.want, "отказ называет лишние ключи: %v", err)
		})
	}
}

func TestDuplicateIDAcrossFilesNamesBothFiles(t *testing.T) {
	for name, c := range map[string]struct {
		main  string
		files []string
		want  string
	}{
		"основной файл и файл арендаторов": {tenantsMain + portal("a"), []string{"tenants.d/x.toml", portal("a")},
			`два арендатора с одинаковым id = "a" — в ` + mainFile + " и в " + tenantsDir + "x.toml"},
		"два файла арендаторов": {tenantsMain, []string{"tenants.d/x.toml", portal("a"), "tenants.d/y.toml", portal("a")},
			`два арендатора с одинаковым id = "a" — в ` + tenantsDir + "x.toml и в " + tenantsDir + "y.toml"},
		"один файл": {tenantsMain, []string{"tenants.d/x.toml", portal("a") + portal("a")},
			`два арендатора с одинаковым id = "a" в ` + tenantsDir + "x.toml"},
		"дважды в основном файле": {tenantsMain + portal("a") + portal("a"), []string{"tenants.d/x.toml", portal("x")},
			`два арендатора с одинаковым id = "a": нарушает`},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout(append([]string{"config.toml", c.main}, c.files...)...)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "одинаковый id обязан отвергаться")
			assert.Containsf(t, err.Error(), c.want, "отказ называет файлы: %v", err)
		})
	}
}

func TestTenantFileErrorsNameTheFile(t *testing.T) {
	ref := `арендатор "a" (` + tenantsDir + `a.toml)`
	for name, c := range map[string]struct{ file, want string }{
		"синтаксис": {"[[tenant]\n", tenantsDir + "a.toml: разбор TOML: toml: line 2: expected end of table array " +
			"name delimiter ']'"},
		"неизвестный ключ": {portal("a") + "kye = \"x\"\n", tenantsDir + "a.toml: неизвестные ключи в конфигурации: tenant.kye"},
		"тип значения":     {"[[tenant]]\nid = \"a\"\nhosts = \"a.example\"\n", tenantsDir + "a.toml: разбор TOML: toml: line 3 (last key \"tenant.hosts\")"},
		"пустой ключ": {"[[tenant]]\nid = \"a\"\n", ref + ": key: ключ подписи пуст — задайте key или key_file в " +
			"файле или переменную BSPUSH_TENANT_A_KEY либо BSPUSH_TENANT_A_KEY_FILE"},
		"алгоритм":          {portal("a") + "algo = \"md5\"\n", ref + `: algo = "md5"`},
		"негодный id":       {"[[tenant]]\nid = \"a b\"\nkey = \"" + key32 + "\"\n", `арендатор "a b" (` + tenantsDir + "a.toml): в id допустимы"},
		"собственный лимит": {portal("a") + "[tenant.limits]\nmax_payload = -1\n", ref + ": limits.max_payload = -1"},
		"имя переменной": {portal("a") + portal("A"), ref + ` и арендатор "A" (` + tenantsDir +
			"a.toml) дают одно имя переменной окружения BSPUSH_TENANT_A_KEY"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain, "tenants.d/a.toml", c.file)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "файл арендаторов с дефектом «%s» обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ называет файл и причину: %v", err)
		})
	}
}

func TestTenantFileWarningsNameTheFile(t *testing.T) {
	fsys := layout("config.toml", tenantsMain, "tenants.d/a.toml", "[[tenant]]\nid = \"a\"\nkey = \"short\"\n")

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "короткий ключ — не отказ: %v", err)
	assert.Truef(t, hasWarning(warnings, `арендатор "a" (`+tenantsDir+"a.toml): ключ короче 32 байт"),
		"предупреждение об арендаторе файла называет файл: %q", warnings)
}

func TestTenantFileEnabledDefaultsToTrue(t *testing.T) {
	fsys := layout("config.toml", tenantsMain+portal("main"),
		"tenants.d/a.toml", portal("on")+portal("off")+"enabled = false\n",
		"tenants.d/b.toml", "tenant = [{ id = \"inline\", key = \""+key32+"\", publish_auth = \"network\" }]\n",
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "арендаторы с enabled и без: %v", err)
	assert.Truef(t, tenantByID(t, cfg, "on").Enabled, "без enabled арендатор файла включён")
	assert.Falsef(t, tenantByID(t, cfg, "off").Enabled, "enabled = false действует")
	assert.Truef(t, tenantByID(t, cfg, "inline").Enabled, "встроенная запись без enabled тоже включена")
	assert.Truef(t, tenantByID(t, cfg, "main").Enabled, "арендатор основного файла включён")
}
