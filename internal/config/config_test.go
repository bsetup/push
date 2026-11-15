package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oneTenant — единственный арендатор с коротким ключом: арендаторы только
// явные (ADR-0067), и конфигурация без [[tenant]] отвергается. Таблица TOML
// идёт первой или перед заголовком другой таблицы: ключи после неё достались
// бы арендатору.
const oneTenant = "[[tenant]]\nid = \"default\"\nkey = \"k\"\n"

// defaultTenant — единственный арендатор default с ключом key: для случаев,
// где ключ имеет значение — его длина (ADR-0060) или пустота, которую
// заполняет BSPUSH_TENANT_DEFAULT_KEY.
func defaultTenant(key string) string {
	return "[[tenant]]\nid = \"default\"\nkey = \"" + key + "\"\n"
}

// noEnv — окружение без единой переменной.
func noEnv(string) (string, bool) { return "", false }

// env строит подстановку окружения из пар ключ-значение.
func env(pairs ...string) func(string) (string, bool) {
	m := make(map[string]string, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// Файл, в котором нет ничего, кроме арендатора, обязан давать рабочую
// конфигурацию: умолчания задокументированы в docs/configuration.md §5 и
// являются частью контракта, а не деталью реализации — по ним написаны
// пресеты и на них ссылается FR-33.
func TestParseTenantOnlyFileYieldsDocumentedDefaults(t *testing.T) {
	// Арендатор — единственное, без чего конфигурации нет (ADR-0067), а его
	// ключ задаётся окружением: проверять здесь надо умолчания остальных
	// ключей, а не это правило.
	cfg, _, err := Parse([]byte(defaultTenant("")), env("BSPUSH_TENANT_DEFAULT_KEY", "k", "BSPUSH_STORE_DSN", "/tmp/s.db"))
	require.NoErrorf(t, err, "конфиг без единого ключа, кроме обязательных, обязан разбираться без ошибки")

	assert.Equalf(t, "standalone", cfg.Server.Mode, "режим по умолчанию")
	assert.Equalf(t, 5*time.Second, cfg.Server.ReadHeaderTimeout.Duration(), "server.read_header_timeout")
	assert.Equalf(t, 120*time.Second, cfg.Server.IdleTimeout.Duration(), "server.idle_timeout")
	// 64 КиБ — вчетверо больше умолчания Node (16 КиБ), но в 16 раз меньше
	// прежнего мегабайта: цена разбора CHANNEL_ID, query и подпротоколов до
	// проверки подписи растёт с длиной (ADR-0061).
	assert.Equalf(t, 64<<10, cfg.Server.MaxHeaderBytes, "server.max_header_bytes")
	assert.Equalf(t, 5*time.Second, cfg.Server.ShutdownDelay.Duration(), "server.shutdown_delay")
	assert.Equalf(t, 30*time.Second, cfg.Server.ShutdownTimeout.Duration(), "server.shutdown_timeout")
	assert.Equalf(t, 30*time.Second, cfg.Server.ReadBodyTimeout.Duration(), "server.read_body_timeout")
	assert.Equalf(t, 1048576, cfg.Server.MaxBufferBytes, "server.max_buffer_bytes")

	assert.Equalf(t, "/bitrix/sub/", cfg.Paths.Sub, "paths.sub")
	assert.Equalf(t, "/bitrix/subws/", cfg.Paths.SubWS, "paths.subws")
	assert.Equalf(t, "/bitrix/pub/", cfg.Paths.Pub, "paths.pub")
	assert.Equalf(t, "/bitrix/rest/", cfg.Paths.Rest, "paths.rest")

	assert.Equalf(t, "sha1", cfg.Security.Algo, "security.algo")

	assert.Equalf(t, 1048576, cfg.Limits.MaxPayload, "limits.max_payload")
	assert.Equalf(t, 100, cfg.Limits.MaxMessagesPerRequest, "limits.max_messages_per_request")
	assert.Equalf(t, 100, cfg.Limits.MaxChannelsPerRequest, "limits.max_channels_per_request")
	assert.Equalf(t, 100, cfg.Limits.MaxConnPerChannel, "limits.max_conn_per_channel")
	assert.Equalf(t, 24*time.Hour, cfg.Limits.MessageTTL.Duration(), "limits.message_ttl")
	assert.Equalf(t, 24*time.Hour, cfg.Limits.ChannelTTL.Duration(), "limits.channel_ttl")
	assert.Equalf(t, 120*time.Second, cfg.Limits.OnlineTTL.Duration(), "limits.online_ttl")
	assert.Equalf(t, 10*time.Second, cfg.Limits.OnlineDelta.Duration(), "limits.online_delta")
	assert.Falsef(t, cfg.Limits.RateLimitEnabled, "ограничение частоты по умолчанию выключено (FR-36)")

	assert.Equalf(t, "info", cfg.Log.Level, "log.level")
	assert.Equalf(t, "json", cfg.Log.Format, "log.format")

	assert.Equalf(t, "127.0.0.1:9090", cfg.Observability.Address, "observability.address")
	assert.Falsef(t, cfg.Observability.PprofEnabled, "pprof по умолчанию выключен")
	assert.Equalf(t, []string{"127.0.0.1/32", "::1/128"}, cfg.Observability.PprofAllow, "observability.pprof_allow")

	assert.Equalf(t, "config", cfg.Tenants.Source, "tenants.source")
	assert.Equalf(t, 30*time.Second, cfg.Tenants.ReloadInterval.Duration(), "tenants.reload_interval")

	// Срок операции и предел пула — у каждого из трёх портов свои: хранилище
	// и присутствие бывают на разных СУБД, а шине нужен срок публикации.
	for port, d := range map[string]Driver{"store": cfg.Store, "bus": cfg.Bus, "presence": cfg.Presence} {
		assert.Equalf(t, 5*time.Second, d.OpTimeout.Duration(), "%s.op_timeout", port)
		assert.Equalf(t, 32, d.MaxOpenConns, "%s.max_open_conns", port)
	}
}

// Отсутствие [[listener]] в файле — не ошибка: подставляются два слушателя —
// подписка наружу и доверенные маршруты на loopback (docs/configuration.md §5,
// раздел [[listener]]).
func TestParseWithoutListenersAddsDefaultPair(t *testing.T) {
	cfg, _, err := Parse([]byte(defaultTenant("")), env("BSPUSH_TENANT_DEFAULT_KEY", "k", "BSPUSH_STORE_DSN", "/tmp/s.db"))
	require.NoError(t, err)

	require.Lenf(t, cfg.Listeners, 2, "должны подставиться два слушателя по умолчанию: %+v", cfg.Listeners)
	assert.Equalf(t, "0.0.0.0:8080", cfg.Listeners[0].Address, "адрес подписки по умолчанию")
	assert.Equalf(t, []string{"sub"}, cfg.Listeners[0].Routes, "наружу по умолчанию слушает только подписка")
	assert.Equalf(t, "127.0.0.1:9010", cfg.Listeners[1].Address, "адрес доверенных маршрутов по умолчанию")
	assert.Equalf(t, []string{"pub", "rest"}, cfg.Listeners[1].Routes,
		"публикация и rest по умолчанию — на loopback")
}
