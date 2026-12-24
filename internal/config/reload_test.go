package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loaded(t *testing.T, pairs ...string) Config {
	t.Helper()
	cfg, _, err := LoadFS(layout(pairs...), mainFile, noEnv, nil)
	require.NoErrorf(t, err, "тестовый набор файлов обязан загружаться: %v", err)
	return cfg
}

func TestReloadAppliesOnlyTenants(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain+"[server]\nshutdown_delay = \"5s\"\n",
		"tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain+"[server]\nshutdown_delay = \"9s\"\n",
		"tenants.d/a.toml", portal("a"), "tenants.d/b.toml", portal("b"))

	next, err := running.WithTenantsOf(fresh)

	require.NoErrorf(t, err, "арендаторы свежего набора годятся работающему процессу: %v", err)
	assert.Equalf(t, []string{"a", "b"}, tenantIDs(next), "арендаторы — из свежего набора")
	assert.Equalf(t, running.Server, next.Server, "[server] — работающего процесса, а не свежего набора")
}

func TestRestartRequiredNamesChangedSections(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	vars := []string{"BSPUSH_LOG_LEVEL", "debug"}
	fresh, _, err := LoadFS(layout(
		"config.toml", "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\ninclude = [\"tenants.d/*.toml\", \"portals.d/*.toml\"]\n"+
			"[server]\nshutdown_delay = \"9s\"\n[[listener]]\naddress = \"127.0.0.1:8010\"\nroutes = [\"sub\"]\n",
		"tenants.d/a.toml", portal("a"),
		"tenants.d/b.toml", portal("b"),
	), mainFile, env(vars...), environ(vars...))
	require.NoErrorf(t, err, "свежий набор обязан загружаться: %v", err)

	sections := RestartRequired(running, fresh)

	assert.Equalf(t, []string{"server", "listener", "log"}, sections,
		"перечисляются разделы, изменённые файлом и окружением, по порядку схемы — без арендаторов и шаблонов")
}

func TestRestartRequiredNamesChangedBusRetention(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain+"[bus]\nretention = \"10m\"\n", "tenants.d/a.toml", portal("a"))

	sections := RestartRequired(running, fresh)

	assert.Equalf(t, []string{"bus"}, sections, "изменённый bus.retention применяется только перезапуском")
}

func TestReloadedTenantsInheritRunningLimits(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain+"[limits]\nmax_payload = 2048\n", "tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain+"[limits]\nmax_payload = 4096\n",
		"tenants.d/a.toml", portal("a")+"[tenant.limits]\nmax_messages_per_request = 5\n")

	next, err := running.WithTenantsOf(fresh)

	require.NoErrorf(t, err, "арендатор годится работающему процессу: %v", err)
	limits := tenantByID(t, next, "a").Limits
	assert.Equalf(t, 2048, limits.MaxPayload, "унаследованный предел — работающего процесса")
	assert.Equalf(t, 5, limits.MaxMessagesPerRequest, "собственный ключ арендатора остаётся его")
}

func TestReloadRefusesTenantsInvalidAgainstRunningSettings(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain+"[limits]\nmessage_ttl = \"48h\"\n",
		"tenants.d/a.toml", portal("a")+"[tenant.limits]\nmessage_ttl = \"36h\"\n")

	_, err := running.WithTenantsOf(fresh)

	require.Errorf(t, err, "арендатор со сроком больше действующего общего обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "a" (etc/bsetup-pushd/tenants.d/a.toml): limits.message_ttl = 36h0m0s`,
		"отказ называет арендатора и файл: %v", err)
	assert.Containsf(t, err.Error(), "больше общего limits.message_ttl = 24h0m0s",
		"отказ называет действующий общий срок, а не срок свежего набора: %v", err)
}

func TestReloadRereadsKeyFile(t *testing.T) {
	fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), key32+"\n")
	running, _, err := LoadFS(fsys, mainFile, noEnv, nil)
	require.NoErrorf(t, err, "первая загрузка: %v", err)
	rotated := "fedcba9876543210fedcba9876543210"
	withSecret(fsys, rotated+"\n")
	fresh, _, err := LoadFS(fsys, mainFile, noEnv, nil)
	require.NoErrorf(t, err, "загрузка после смены ключа: %v", err)

	next, err := running.WithTenantsOf(fresh)

	require.NoErrorf(t, err, "перечитывание с новым ключом обязано проходить: %v", err)
	assert.Equalf(t, rotated, tenantByID(t, next, "default").Key, "ключ — из файла на момент перечитывания")
}

func TestReloadRefusesChangedTenantSource(t *testing.T) {
	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain+"source = \"both\"\ndsn = \"/tmp/t.db\"\n",
		"tenants.d/a.toml", portal("a"))

	_, err := running.WithTenantsOf(fresh)

	require.Errorf(t, err, "смена источника арендаторов перечитыванием обязана отвергаться")
	assert.Containsf(t, err.Error(), `tenants.source = "both" вместо действующего "config"`,
		"отказ называет оба источника: %v", err)
}
