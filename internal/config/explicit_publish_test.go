package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declared — [[tenant]] с id, ключом полной длины, хостом <id>.example и
// явным способом защиты публикации auth.
func declared(id, auth string) string {
	return undeclaredPortal(id) + "publish_auth = \"" + auth + "\"\n"
}

// undeclaredMark — начало отказа арендатору без publish_auth среди нескольких.
const undeclaredMark = "publish_auth не объявлен — при двух и более арендаторах способ защиты публикации " +
	"объявляется у каждого"

// Второй портал рядом с первым требует объявить способ защиты публикации у
// обоих (FR-62, ADR-0075): network между порталами одной машины молча
// открывал бы публикацию каждого соседу. Правило считает весь набор файлов,
// основной и файлы арендаторов, включая отключённых, а отказ называет каждого
// необъявленного по id и файлу. Единственный арендатор без поля принимается:
// это однопортальная установка.
func TestSeveralTenantsMustDeclarePublishAuth(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  []string // пусто — принимается
	}{
		{name: "единственный без поля", files: []string{"tenants.d/a.toml", undeclaredPortal("a")}},
		{name: "оба объявлены", files: []string{
			"tenants.d/a.toml", declared("a", PublishAuthNetwork), "tenants.d/b.toml", declared("b", PublishAuthNetwork),
		}},
		{
			name:  "второй портал рядом с необъявленным первым",
			files: []string{"tenants.d/a.toml", undeclaredPortal("a"), "tenants.d/b.toml", declared("b", PublishAuthNetwork)},
			want:  []string{`арендатор "a" (` + tenantsDir + `a.toml): ` + undeclaredMark},
		},
		{
			name: "отключённый тоже считается",
			files: []string{
				"tenants.d/a.toml",
				declared("a", PublishAuthNetwork),
				"tenants.d/b.toml",
				undeclaredPortal("b") + "enabled = false\n",
			},
			want: []string{`арендатор "b" (` + tenantsDir + `b.toml): ` + undeclaredMark},
		},
		{
			name:  "оба необъявленных называются оба",
			files: []string{"tenants.d/a.toml", undeclaredPortal("a"), "tenants.d/b.toml", undeclaredPortal("b")},
			want:  []string{`арендатор "a" (` + tenantsDir + `a.toml)`, `арендатор "b" (` + tenantsDir + `b.toml)`},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := LoadFS(layout(append([]string{"config.toml", tenantsMain}, c.files...)...), mainFile, noEnv, nil)

			if len(c.want) == 0 {
				assert.NoErrorf(t, err, "набор обязан приниматься: %v", err)
				return
			}
			require.Errorf(t, err, "набор без объявления обязан отвергаться")
			for _, want := range c.want {
				assert.Containsf(t, err.Error(), want, "отказ называет арендатора и файл: %v", err)
			}
		})
	}
}

// Способ, секрет и путь файла секрета задаются и переменными
// BSPUSH_TENANT_<ID>_PUBLISH_*: арендатора они находят по id (ADR-0066), и
// необъявленный в файле способ объявляет переменная.
func TestPublishAuthComesFromTenantEnv(t *testing.T) {
	vars := []string{
		"BSPUSH_TENANT_A_PUBLISH_AUTH", PublishAuthNetwork,
		"BSPUSH_TENANT_B_PUBLISH_AUTH", PublishAuthNetwork,
	}
	fsys := layout(
		"config.toml",
		tenantsMain,
		"tenants.d/a.toml",
		undeclaredPortal("a"),
		"tenants.d/b.toml",
		undeclaredPortal("b"),
	)

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "способ из окружения объявляет его у обоих: %v", err)
	assert.Emptyf(t, warnings, "переменные способа известны: %q", warnings)
	assert.Equalf(t, PublishAuthNetwork, tenantByID(t, cfg, "a").PublishAuth, "publish_auth арендатора a из окружения")

	names := tenantEnvNames(&Tenant{ID: "portal-a"})
	for _, want := range []string{
		"BSPUSH_TENANT_PORTAL_A_PUBLISH_AUTH", "BSPUSH_TENANT_PORTAL_A_PUBLISH_SECRET",
		"BSPUSH_TENANT_PORTAL_A_PUBLISH_SECRET_FILE",
	} {
		assert.Containsf(t, names, want, "переменная %s адресует арендатора portal-a", want)
	}
}

// Валидатор применяет правило префикса пути (ADR-0078): id, при котором /<id>/
// совпадает с началом пути из [paths] или сегментом маршрута оригинала,
// отвергается при старте; отказ называет арендатора, id и путь.
func TestValidatorRefusesPrefixIDClashingWithPaths(t *testing.T) {
	for name, c := range map[string]struct{ src, want string }{
		"default при путях по умолчанию": {defaultTenant(key32) + "[store]\ndsn = \"/tmp/s.db\"\n", ""},
		"начало пути": {
			"[[tenant]]\nid = \"push\"\nkey = \"" + key32 + "\"\n[store]\ndsn = \"/tmp/s.db\"\n" +
				"[paths]\nsub = \"/push/sub/\"\n",
			`арендатор "push": id "push": префикс /push/ — начало paths.sub = "/push/sub/"`,
		},
		"сегмент маршрута оригинала": {
			"[[tenant]]\nid = \"systemctl\"\nkey = \"" + key32 + "\"\n[store]\ndsn = \"/tmp/s.db\"\n",
			`арендатор "systemctl": id "systemctl": /systemctl/ — путь маршрута оригинала`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			if c.want == "" {
				assert.NoErrorf(t, err, "id default при путях по умолчанию принимается: %v", err)
				return
			}
			require.Errorf(t, err, "id, неотличимый от маршрута, обязан отвергаться")
			assert.Containsf(t, err.Error(), c.want, "отказ называет арендатора, id и путь: %v", err)
		})
	}
}

// Перечитывание проверяет свежих арендаторов правилами режима и префикса
// против настроек работающего процесса (FR-57, FR-62): id, неотличимый от
// маршрута по путям работающего процесса, отвергается, хотя свежий набор с
// другими путями его принял бы, а набор с необъявленным способом до
// работающего процесса не доходит.
func TestReloadChecksPublishAuthAndPrefixAgainstRunningSettings(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain+"[paths]\npub = \"/push/pub/\"\n",
		"tenants.d/a.toml", portal("a"))

	t.Run("пути работающего процесса", func(t *testing.T) {
		fresh := loaded(t, "config.toml", tenantsMain, "tenants.d/push.toml", portal("push"))

		_, err := running.WithTenantsOf(fresh)

		require.Errorf(t, err, "id push неотличим от пути /push/pub/ работающего процесса")
		assert.Containsf(t, err.Error(), `id "push": префикс /push/ — начало paths.pub = "/push/pub/"`,
			"отказ называет путь работающего процесса: %v", err)
	})
	t.Run("объявление у каждого", func(t *testing.T) {
		fresh := loaded(t, "config.toml", tenantsMain,
			"tenants.d/a.toml", declared("a", PublishAuthNetwork), "tenants.d/b.toml", declared("b", PublishAuthNetwork))
		fresh.TenantList[1].PublishAuth = ""

		_, err := running.WithTenantsOf(fresh)

		require.Errorf(t, err, "свежий набор с необъявленным способом обязан отвергаться")
		assert.Containsf(t, err.Error(), `арендатор "b" (`+tenantsDir+`b.toml): `+undeclaredMark,
			"отказ называет необъявленного: %v", err)
	})
}

// При tenants.source = "sql" арендаторы основного файла не действуют: их
// заменяет таблица, и правило объявления их не считает. Строки таблицы
// проверяет реестр (ADR-0075).
func TestPublishAuthIsNotCheckedForIgnoredMainTenants(t *testing.T) {
	src := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"sql\"\ndsn = \"/tmp/t.db\"\n" + undeclaredPortal(
		"a",
	) + undeclaredPortal(
		"b",
	)

	_, _, err := Parse([]byte(src), noEnv)

	assert.NoErrorf(t, err, "арендаторы основного файла при source = sql не действуют: %v", err)
}
