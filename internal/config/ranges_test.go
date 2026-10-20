package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rangesBase = "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n"

// Знак и диапазон каждого числа и каждой длительности, кроме [limits]
// (их — TestNonPositiveLimitsAreRejected и враждебные конфигурации): ноль и
// отрицательное значение не означают «без предела», а молча подменялись
// умолчанием или выключали проверку (П8-02, П11-09).
func TestServerDriverAndTenantSourceRangesAreChecked(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"idle_timeout = 0s":            {"[server]\nidle_timeout=\"0s\"\n", "server.idle_timeout = 0s"},
		"shutdown_delay < 0":           {"[server]\nshutdown_delay=\"-1s\"\n", "server.shutdown_delay = -1s"},
		"max_header_bytes = 0":         {"[server]\nmax_header_bytes=0\n", "server.max_header_bytes = 0"},
		"store.op_timeout = 0s":        {"", "store.op_timeout = 0s"},
		"bus.max_open_conns = 0":       {"[bus]\nmax_open_conns=0\n", "bus.max_open_conns = 0"},
		"presence.op_timeout < 0":      {"[presence]\nop_timeout=\"-1s\"\n", "presence.op_timeout = -1s"},
		"presence.max_open_conns < 0":  {"[presence]\nmax_open_conns=-3\n", "presence.max_open_conns = -3"},
		"online_delta = 0s":            {"[limits]\nonline_delta=\"0s\"\n", "limits.online_delta = 0s"},
		"message_ttl меньше секунды":   {"[limits]\nmessage_ttl=\"500ms\"\n", "limits.message_ttl = 500ms"},
		"rate_limit_pub_rps < 0":       {"[limits]\nrate_limit_pub_rps=-1\n", "limits.rate_limit_pub_rps = -1"},
		"rate_limit_sub_burst < 0":     {"[limits]\nrate_limit_sub_burst=-2\n", "limits.rate_limit_sub_burst = -2"},
		"reload_interval < 0 при both": {"[tenants]\nsource=\"both\"\ndsn=\"t.db\"\nreload_interval=\"-1s\"\n", "tenants.reload_interval = -1s"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			getenv := noEnv
			if c.src == "" {
				// [store] уже объявлен базой, и второй раз таблицу TOML не
				// открыть — срок операции приходит окружением.
				getenv = env("BSPUSH_STORE_OP_TIMEOUT", "0s")
			}
			_, _, err := Parse([]byte(rangesBase+c.src), getenv)

			require.Errorf(t, err, "%s обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть ключ и значение: %v", err)
		})
	}
}

// Границы включительные там, где ноль осмыслен: пауза остановки в ноль —
// «без паузы», нулевой порог частоты — умолчание ограничителя, а
// reload_interval при source = "config" не читается вовсе.
func TestMeaningfulZeroesAreAccepted(t *testing.T) {
	for name, src := range map[string]string{
		"shutdown_delay = 0s":             "[server]\nshutdown_delay=\"0s\"\n",
		"rate_limit_pub_rps = 0":          "[limits]\nrate_limit_enabled=true\nrate_limit_pub_rps=0\n",
		"reload_interval = 0s при config": "[tenants]\nreload_interval=\"0s\"\n",
		"сроки ровно в секунду":           "[limits]\nmessage_ttl=\"1s\"\nchannel_ttl=\"1s\"\nonline_ttl=\"1s\"\n",
		"max_channels_per_request = 1":    "[limits]\nmax_channels_per_request=1\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(rangesBase+src), noEnv)

			require.NoErrorf(t, err, "%s обязан приниматься: %v", name, err)
		})
	}
}

// Пути маршрутов различны попарно: два ключа с одним путём делают маршруты
// неразличимыми для роутера.
func TestEqualPathsAreRejected(t *testing.T) {
	_, _, err := Parse([]byte(rangesBase+"[paths]\nrest=\"/bitrix/pub/\"\n"), noEnv)

	require.Errorf(t, err, "paths.rest, совпавший с paths.pub, обязан отвергаться")
	assert.Containsf(t, err.Error(), `paths.pub и paths.rest совпадают ("/bitrix/pub/")`, "отказ обязан называть пару: %v", err)
}

// server.instance_suffix входит в uid процесса — в /server-stat/, ключи Redis
// и строку таблицы процессов (ADR-0019).
func TestInstanceSuffixGrammar(t *testing.T) {
	for _, bad := range []string{"a b", "a/b", "узел", "x\\n", "0123456789012345678901234567890123"} {
		_, _, err := Parse([]byte(rangesBase+"[server]\ninstance_suffix=\""+bad+"\"\n"), noEnv)
		require.Errorf(t, err, "instance_suffix %q обязан отвергаться", bad)
		assert.Containsf(t, err.Error(), "server.instance_suffix", "отказ обязан называть ключ: %v", err)
	}
	for _, good := range []string{"", "node-1", "eu_west.2"} {
		_, _, err := Parse([]byte(rangesBase+"[server]\ninstance_suffix=\""+good+"\"\n"), noEnv)
		require.NoErrorf(t, err, "instance_suffix %q обязан приниматься", good)
	}
}
