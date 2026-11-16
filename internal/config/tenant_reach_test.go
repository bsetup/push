package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noHostsWarning — общая часть предупреждения о недостижимом арендаторе.
const noHostsWarning = "без hosts и client_id: при нескольких арендаторах запросы к нему получат 4025"

// defaultWithoutHosts — tenants.d/default.toml, каким его создаёт установка
// пакета: ключ есть, hosts и client_id нет, — со способом защиты публикации:
// рядом с соседом он объявляется у каждого (FR-62).
const defaultWithoutHosts = "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\npublish_auth = \"network\"\n"

// Единственному арендатору реестр отдаёт любой запрос (FR-42), а при соседях
// находит арендатора только по clientId или Host (FR-41): default без hosts
// рядом с файлом второго портала получает 4025 на каждый запрос, и публикации
// его портала теряются молча. Сосед считается и отключённый — единственного
// реестр выбирает из всего списка.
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

			require.NoErrorf(t, err, "%s: недостижимый арендатор — предупреждение, а не отказ: %v", name, err)
			want := `арендатор "default" (` + tenantsDir + "default.toml) " + noHostsWarning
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
	assert.Falsef(t, hasWarning(warnings, `арендатор "b"`), "client_id достаточно и без hosts: %q", warnings)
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
