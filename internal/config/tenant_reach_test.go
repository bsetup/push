package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	noHostsWarning          = "без hosts: при нескольких арендаторах браузеры найдут его только по префиксу пути, иначе 4025"
	noBrowserWarning        = "без hosts недостижим для браузера"
	openToNeighboursWarning = "с publish_auth = \"network\" рядом с basic-арендаторами: в него публикует любой"
)

const defaultWithoutHosts = "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\npublish_auth = \"network\"\n"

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

func TestCloudTenantsAreNotWarnedAboutReach(t *testing.T) {
	src := cloudMain + "[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "-b\"\nclient_id = \"" + cloudClientB + "\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "облачные арендаторы без hosts принимаются: %v", err)
	for _, w := range []string{noHostsWarning, noBrowserWarning, openToNeighboursWarning} {
		assert.Falsef(t, hasWarning(warnings, w), "облачного арендатора находят clientId и префикс: %q", warnings)
	}
}

func TestSingleTenantWithoutHostsIsNotWarned(t *testing.T) {
	fsys := layout("config.toml", tenantsMain, "tenants.d/default.toml", defaultWithoutHosts)

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "установка с одним порталом: %v", err)
	assert.Falsef(t, hasWarning(warnings, noHostsWarning), "единственному арендатору признаки не нужны: %q", warnings)
}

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
