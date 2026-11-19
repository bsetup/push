package config

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Переменные BSPUSH_TENANT_<ID>_* находят арендатора файла по id так же,
// как арендатора основного файла (ADR-0066): окружение накладывается после
// того, как арендаторы файлов дописаны. Переменная id, которого нет ни в
// одном файле, — предупреждение, а не новый арендатор.
func TestTenantEnvAddressesFileTenantByID(t *testing.T) {
	vars := []string{
		"BSPUSH_TENANT_PORTAL_A_KEY", key32,
		"BSPUSH_TENANT_PORTAL_B_HOSTS", "b.example,c.example",
		"BSPUSH_TENANT_PORTAL_B_LIMITS_MAX_PAYLOAD", "2048",
		"BSPUSH_TENANT_PORTAL_C_KEY", key32,
	}
	fsys := layout("config.toml", tenantsMain,
		"tenants.d/portals.toml", "[[tenant]]\nid = \"portal-a\"\nkey = \"\"\nhosts = [\"a.example\"]\n"+
			"publish_auth = \"network\"\n"+portal("portal-b"))

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "ключ арендатора файла из окружения: %v", err)
	assert.Equalf(t, key32, tenantByID(t, cfg, "portal-a").Key, "BSPUSH_TENANT_PORTAL_A_KEY задаёт ключ арендатора файла")
	b := tenantByID(t, cfg, "portal-b")
	assert.Equalf(t, []string{"b.example", "c.example"}, b.Hosts, "BSPUSH_TENANT_PORTAL_B_HOSTS заменяет hosts файла")
	assert.Equalf(t, 2048, b.Limits.MaxPayload, "лимит арендатора файла из окружения")
	assert.Equalf(t, []string{"portal-a", "portal-b"}, tenantIDs(cfg), "окружение арендаторов не добавляет")
	require.Lenf(t, warnings, 1, "одно предупреждение — о переменной без арендатора: %q", warnings)
	assert.Containsf(t, warnings[0], "BSPUSH_TENANT_PORTAL_C_KEY не соответствует ни одному ключу",
		"переменная id, которого нет в файлах, не действует: %q", warnings[0])
}

// Действует слитое значение tenants.include: фрагмент переопределяет шаблоны
// основного файла целиком, как любой массив, а пустой список выключает файлы
// арендаторов. Относительный шаблон отсчитывается от каталога основного
// файла, в каком бы файле он ни стоял.
func TestTenantIncludeCanBeOverriddenByFragment(t *testing.T) {
	tenants := []string{
		"tenants.d/a.toml", portal("a"),
		"portals.d/b.toml", portal("b"),
		"conf.d/portals.d/c.toml", portal("c"),
	}
	for name, c := range map[string]struct {
		fragment string
		include  []string
		ids      []string
	}{
		"другой каталог": {"[tenants]\ninclude = [\"portals.d/*.toml\"]\n", []string{"portals.d/*.toml"},
			[]string{"main", "b"}},
		"пустой список": {"[tenants]\ninclude = []\n", []string{}, []string{"main"}},
		"без tenants.include": {"[tenants]\nreload_interval = \"10s\"\n", []string{"tenants.d/*.toml"},
			[]string{"main", "a"}},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout(append([]string{"config.toml", overridableMain, "conf.d/50-tenants.toml", c.fragment},
				tenants...)...)

			cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.NoErrorf(t, err, "tenants.include из фрагмента: %v", err)
			assert.Equalf(t, c.include, cfg.Tenants.Include, "действует слитое значение tenants.include")
			assert.Equalf(t, c.ids, tenantIDs(cfg), "арендаторы — из файлов действующих шаблонов")
		})
	}
}

// overridableMain — основной файл с include фрагментов, tenants.include и
// своим арендатором.
const overridableMain = includeConfD + tenantsMain + "[[tenant]]\nid = \"main\"\nkey = \"" + key32 + "\"\n" +
	"publish_auth = \"network\"\n"

// Отказ шаблона tenants.include называет файл, который задал действующее
// значение (фрагмент, если он переопределил основной), а путь отсчитан от
// каталога основного файла.
func TestTenantsIncludeErrorNamesTheFileThatSetIt(t *testing.T) {
	fsys := layout("config.toml", overridableMain, "conf.d/50-tenants.toml", "[tenants]\ninclude = [\"portals.toml\"]\n")

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "буквальный файл арендаторов, которого нет, обязан отвергаться")
	assert.Containsf(t, err.Error(), etcDir+`conf.d/50-tenants.toml: tenants.include "portals.toml": файла `+
		etcDir+"portals.toml нет", "отказ называет фрагмент, шаблон и путь от каталога основного файла: %v", err)
}

// Фрагмент файлом арендаторов не бывает: файл, найденный и include, и
// tenants.include, отвергается. Отказ называет файл и оба ключа и для пустого
// файла, и для файла с общей настройкой.
func TestFileIncludedAsFragmentAndTenantFileIsRefused(t *testing.T) {
	for name, file := range map[string]string{"пустой": "", "с общей настройкой": "[log]\nlevel = \"warn\"\n"} {
		t.Run(name, func(t *testing.T) {
			main := includeConfD + "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = [\"conf.d/*.toml\"]\n" + portal("main")

			_, _, err := LoadFS(layout("config.toml", main, "conf.d/a.toml", file), mainFile, noEnv, nil)

			require.Errorf(t, err, "файл и фрагмент, и файл арендаторов обязан отвергаться")
			assert.Containsf(t, err.Error(), mainFile+": tenants.include: файл "+etcDir+"conf.d/a.toml уже подключён include",
				"отказ называет файл и оба ключа: %v", err)
		})
	}
}

// Каталога файлов арендаторов нет — предупреждение, а не отказ: контейнер
// без смонтированного tenants.d стартует с арендаторами основного файла.
func TestMissingTenantDirectoryIsWarnedNotRefused(t *testing.T) {
	cfg, warnings, err := LoadFS(layout("config.toml", tenantsMain+portal("main")), mainFile, noEnv, nil)

	require.NoErrorf(t, err, "отсутствующий каталог файлов арендаторов не отказ: %v", err)
	require.Lenf(t, warnings, 1, "одно предупреждение о каталоге: %q", warnings)
	assert.Containsf(t, warnings[0],
		`каталога etc/bsetup-pushd/tenants.d из tenants.include "tenants.d/*.toml" нет: арендаторы из него не читаются`,
		"предупреждение называет каталог, шаблон и следствие: %q", warnings[0])
	assert.Equalf(t, []string{"main"}, tenantIDs(cfg), "арендатор основного файла")
}

// Без каталога файлов арендаторов и без арендаторов основного файла — отказ
// «ни одного арендатора», и предупреждение о каталоге приходит вместе с ним:
// оно объясняет, откуда арендаторы не пришли.
func TestMissingTenantDirectoryIsWarnedAlongWithNoTenantsRefusal(t *testing.T) {
	_, warnings, err := LoadFS(layout("config.toml", tenantsMain), mainFile, noEnv, nil)

	require.Errorf(t, err, "без каталога и без арендаторов основного файла арендаторов нет")
	assert.Containsf(t, err.Error(), "не задан ни один арендатор", "отказ называет причину: %v", err)
	assert.Truef(t, hasWarning(warnings, "каталога etc/bsetup-pushd/tenants.d"),
		"предупреждение о каталоге приходит вместе с отказом: %q", warnings)
}

// Отказ «ни одного арендатора» называет оба места, где арендатора
// объявляют: основной файл и файлы арендаторов. Пустой tenants.d, каким он
// бывает у образа без смонтированных порталов, даёт этот отказ; README.md и
// .draft.toml в нём файлами арендаторов не считаются.
func TestNoTenantsRefusalMentionsTenantFiles(t *testing.T) {
	fsys := fstest.MapFS{
		mainFile:                         {Data: []byte(tenantsMain)},
		etcDir + "tenants.d":             {Mode: fs.ModeDir | 0o750},
		etcDir + "tenants.d/README.md":   {Data: []byte("арендаторы — *.toml")},
		etcDir + "tenants.d/.draft.toml": {Data: []byte(portal("draft"))},
	}

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "пустой каталог файлов арендаторов — ни одного арендатора")
	for _, want := range []string{"не задан ни один арендатор", "в основном файле или в файле арендаторов",
		"[tenants] include (tenants.d/*.toml)", "BSPUSH_TENANT_<ID>_KEY"} {
		assert.Containsf(t, err.Error(), want, "отказ называет, где объявить арендатора: %v", err)
	}
	assert.Emptyf(t, warnings, "каталог есть — предупреждать не о чем: %q", warnings)
}

// Шаблоны tenants.include подчиняются тем же правилам, что include, а отказ
// называет ключ tenants.include, шаблон и основной файл.
func TestTenantsIncludePatternsFollowIncludeRules(t *testing.T) {
	for name, c := range map[string]struct{ include, want string }{
		"буквальный путь без файла": {`["portals.toml"]`, `tenants.include "portals.toml": файла ` + etcDir + "portals.toml нет"},
		"подстановка в каталоге":    {`["*/a.toml"]`, `tenants.include "*/a.toml": подстановка допустима только в имени файла`},
		"файл двумя шаблонами": {`["tenants.d/*.toml", "tenants.d/a.toml"]`, `tenants.include "tenants.d/a.toml": файл ` +
			tenantsDir + `a.toml уже включён шаблоном "tenants.d/*.toml"`},
		"основной файл": {`["*.toml"]`, `tenants.include "*.toml": основной файл не бывает файлом арендаторов`},
	} {
		t.Run(name, func(t *testing.T) {
			main := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = " + c.include + "\n"

			_, _, err := LoadFS(layout("config.toml", main, "tenants.d/a.toml", portal("a")), mainFile, noEnv, nil)

			require.Errorf(t, err, "шаблон %s обязан отвергаться", c.include)
			assert.Containsf(t, err.Error(), mainFile+": "+c.want, "отказ называет файл, ключ и шаблон: %v", err)
		})
	}
}

// Parse разбирает содержимое без файловой системы, и файлов арендаторов ему
// читать неоткуда: tenants.include отвергается, а не пропускается молча,
// потому что пропущенный файл оставил бы конфигурацию без его порталов.
func TestParseRefusesTenantsInclude(t *testing.T) {
	for name, include := range map[string]string{"шаблон": `["tenants.d/*.toml"]`, "пустой список": "[]"} {
		t.Run(name, func(t *testing.T) {
			src := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = " + include + "\n" + portal("a")

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "tenants.include в Parse обязан отвергаться")
			assert.Containsf(t, err.Error(), "tenants.include: файлы арендаторов читает только загрузка",
				"отказ называет причину: %v", err)
		})
	}
}

// Набор файлов арендаторов задаёт только конфигурация: окружение его не
// меняет, и BSPUSH_TENANTS_INCLUDE — переменная, не соответствующая ни
// одному ключу.
func TestTenantsIncludeIsNotSetByEnvironment(t *testing.T) {
	vars := []string{"BSPUSH_TENANTS_INCLUDE", "tenants.d/*.toml"}
	fsys := layout("config.toml", "[store]\ndsn = \"/tmp/s.db\"\n"+portal("main"), "tenants.d/a.toml", portal("a"))

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "конфигурация без tenants.include: %v", err)
	assert.Equalf(t, []string{"main"}, tenantIDs(cfg), "BSPUSH_TENANTS_INCLUDE файлов арендаторов не читает")
	assert.Equalf(t, []string{mainFile}, cfg.Files(), "прочитан только основной файл")
	assert.Truef(t, hasWarning(warnings, "BSPUSH_TENANTS_INCLUDE не соответствует ни одному ключу"),
		"о переменной tenants.include предупреждение: %q", warnings)
}
