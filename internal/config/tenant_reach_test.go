package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Тексты предупреждений FR-64 — общие части, без имени арендатора.
const (
	// noHostsWarning — арендатор без hosts: браузеры найдут его только по
	// префиксу пути.
	noHostsWarning = "без hosts: при нескольких арендаторах браузеры найдут его только по префиксу пути, иначе 4025"
	// noBrowserWarning — арендатор без hosts с id не из латинских букв.
	noBrowserWarning = "без hosts недостижим для браузера"
	// openToNeighboursWarning — network рядом с basic.
	openToNeighboursWarning = "с publish_auth = \"network\" рядом с basic-арендаторами: в него публикует любой"
)

// defaultWithoutHosts — tenants.d/default.toml, каким его создаёт установка
// пакета: ключ есть, hosts и client_id нет, — со способом защиты публикации:
// рядом с соседом он объявляется у каждого (FR-62).
const defaultWithoutHosts = "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\npublish_auth = \"network\"\n"

// Единственному арендатору реестр отдаёт любой запрос (FR-42), а при соседях
// браузер находит арендатора только по Host или по префиксу пути /<id>/
// (FR-41, FR-65): clientId в обычном режиме называет публикацию портала, а не
// подписку браузера. default без hosts рядом с файлом второго портала
// получает 4025 на каждую подписку без префикса — и client_id этого не
// меняет (FR-64). Сосед считается и отключённый — единственного реестр
// выбирает из всего списка.
func TestTenantWithoutHostsAmongSeveralIsWarned(t *testing.T) {
	cases := map[string]string{
		"сосед включён":  portal("portal-b"),
		"сосед отключён": portal("portal-b") + "enabled = false\n",
	}
	for name, neighbour := range cases {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain,
				"tenants.d/default.toml", defaultWithoutHosts,
				"tenants.d/portal-b.toml", neighbour)

			_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.NoErrorf(t, err, "%s: арендатор без hosts — предупреждение, а не отказ: %v", name, err)
			want := `арендатор "default" (` + tenantsDir + "default.toml) " + noHostsWarning +
				" — задайте hosts (домен портала) или адреса подписки портала с префиксом /default/ (FR-64, FR-65)"
			assert.Truef(t, hasWarning(warnings, want), "%s: ожидалось %q, получено: %q", name, want, warnings)
			assert.Falsef(t, hasWarning(warnings, `арендатор "portal-b"`), "%s: у portal-b есть hosts: %q", name, warnings)
		})
	}

	src := "[store]\ndsn = \"/tmp/s.db\"\n[[tenant]]\nid = \"a\"\nkey = \"" + key32 + "\"\npublish_auth = \"network\"\n" +
		"[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "\"\nclient_id = \"b\"\npublish_auth = \"network\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "арендаторы основного файла: %v", err)
	assert.Truef(t, hasWarning(warnings, `арендатор "a" `+noHostsWarning),
		"арендатор основного файла назван по id, без файла: %q", warnings)
	assert.Truef(t, hasWarning(warnings, `арендатор "b" `+noHostsWarning),
		"client_id называет публикацию, а не браузер: без hosts и он находится только по префиксу: %q", warnings)
}

// id не из латинских букв в пути приходит закодированным процентами, и
// префиксом /<id>/ браузер арендатора не назовёт (ADR-0078): без hosts такой
// арендатор среди нескольких недостижим для браузера вовсе. С hosts —
// достижим, предупреждать не о чем.
func TestNonLatinTenantWithoutHostsIsUnreachableForBrowsers(t *testing.T) {
	cases := map[string]struct {
		hosts string
		want  bool
	}{
		"без hosts": {hosts: "", want: true},
		"с hosts":   {hosts: "hosts = [\"portal.example\"]\n", want: false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			src := "[store]\ndsn = \"/tmp/s.db\"\n" + portal("portal-b") +
				"[[tenant]]\nid = \"портал\"\nkey = \"" + key32 + "\"\npublish_auth = \"network\"\n" + c.hosts

			_, warnings, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "%s: не-латинский id в обычном режиме допустим: %v", name, err)
			want := `арендатор "портал" ` + noBrowserWarning
			assert.Equalf(t, c.want, hasWarning(warnings, want), "%s: предупреждение %q, получено: %q", name, want, warnings)
			assert.Falsef(t, hasWarning(warnings, `арендатор "портал" `+noHostsWarning),
				"%s: префиксом не-латинский id не служит, и совет о префиксе увёл бы не туда: %q", name, warnings)
		})
	}
}

// Рядом с basic-арендаторами network-арендатор — тот, в которого соседние
// порталы публикуют без пароля: предупреждение называет каждого включённого
// network-арендатора, по одному на арендатора. Basic-арендатор, отключённый
// тоже, говорит, что порталы разделены. Одни network или одни basic
// предупреждения не дают; отключённого network публикация не достигает (4036).
func TestNetworkTenantAmongBasicIsWarned(t *testing.T) {
	basicPortal := func(id, secret string) string {
		return undeclaredPortal(id) + "publish_auth = \"basic\"\npublish_secret = \"" + secret + "\"\n"
	}
	cases := map[string]struct {
		tenants string
		want    []string
	}{
		"network и basic": {
			tenants: portal("portal-a") + portal("portal-c") + basicPortal("portal-b", secretB),
			want:    []string{"portal-a", "portal-c"},
		},
		"network и отключённый basic": {
			tenants: portal("portal-a") + basicPortal("portal-b", secretB) + "enabled = false\n",
			want:    []string{"portal-a"},
		},
		"отключённый network и basic": {
			tenants: portal("portal-a") + "enabled = false\n" + basicPortal("portal-b", secretB),
		},
		"одни network": {tenants: portal("portal-a") + portal("portal-b")},
		"одни basic":   {tenants: basicPortal("portal-a", secretA) + basicPortal("portal-b", secretB)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, warnings, err := Parse([]byte("[store]\ndsn = \"/tmp/s.db\"\n"+c.tenants), noEnv)

			require.NoErrorf(t, err, "%s: смесь способов допустима: %v", name, err)
			var got []string
			for _, id := range []string{"portal-a", "portal-b", "portal-c"} {
				n := 0
				for _, w := range warnings {
					if hasWarning([]string{w}, `арендатор "`+id+`" `+openToNeighboursWarning) {
						n++
					}
				}
				require.LessOrEqualf(t, n, 1, "%s: одна запись на арендатора %s: %q", name, id, warnings)
				if n == 1 {
					got = append(got, id)
				}
			}
			assert.Equalf(t, c.want, got, "%s: предупреждены network-арендаторы рядом с basic: %q", name, warnings)
		})
	}
}

// Облачного арендатора всегда находят clientId и префикс пути (FR-61, FR-65):
// ни hosts, ни способа публикации у него не спрашивают.
func TestCloudTenantsAreNotWarnedAboutReach(t *testing.T) {
	src := cloudMain + "[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "-b\"\nclient_id = \"" + cloudClientB + "\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "облачные арендаторы без hosts принимаются: %v", err)
	for _, w := range []string{noHostsWarning, noBrowserWarning, openToNeighboursWarning} {
		assert.Falsef(t, hasWarning(warnings, w), "облачного арендатора находят clientId и префикс: %q", warnings)
	}
}

// Единственный арендатор без hosts и client_id — однопортальная установка как
// есть: ему достаётся любой запрос, предупреждать не о чем.
func TestSingleTenantWithoutHostsIsNotWarned(t *testing.T) {
	fsys := layout("config.toml", tenantsMain, "tenants.d/default.toml", defaultWithoutHosts)

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "установка с одним порталом: %v", err)
	assert.Falsef(t, hasWarning(warnings, noHostsWarning), "единственному арендатору признаки не нужны: %q", warnings)
}

// Предупреждение строится по действующим арендаторам итоговой конфигурации.
// Отключённый не обслуживается вовсе (4036), и признаки ему не нужны; hosts,
// заданные окружением, валидатор видит; при tenants.source = "sql" арендаторы
// основного файла не действуют, и о них сказано другое предупреждение.
func TestNoHostsWarningFollowsEffectiveTenants(t *testing.T) {
	cases := map[string]struct {
		src    string
		getenv func(string) (string, bool)
	}{
		"отключённый без hosts": {
			src: "[store]\ndsn = \"/tmp/s.db\"\n" + portal("on") +
				"[[tenant]]\nid = \"off\"\nkey = \"" + key32 + "\"\nenabled = false\npublish_auth = \"network\"\n",
			getenv: noEnv,
		},
		"hosts из окружения": {
			src:    "[store]\ndsn = \"/tmp/s.db\"\n" + defaultWithoutHosts + portal("portal-b"),
			getenv: env("BSPUSH_TENANT_DEFAULT_HOSTS", "a.example"),
		},
		"tenants.source = sql": {
			src: "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"sql\"\ndsn = \"t.db\"\n" +
				defaultWithoutHosts + portal("portal-b"),
			getenv: noEnv,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, warnings, err := Parse([]byte(c.src), c.getenv)

			require.NoErrorf(t, err, "%s: конфигурация корректна: %v", name, err)
			assert.Falsef(t, hasWarning(warnings, noHostsWarning), "%s: предупреждать не о чем: %q", name, warnings)
		})
	}
}
