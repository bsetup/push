package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rangesBase = oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n"

// Знак и диапазон каждого числа и каждой длительности, кроме пределов [limits],
// которые закрывают TestNonPositiveLimitsAreRejected и враждебные
// конфигурации: ноль и отрицательное значение отвергаются, потому что «без
// предела» они не означают, а без проверки молча подменялись бы умолчанием
// или выключали бы предел.
func TestServerDriverAndTenantSourceRangesAreChecked(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"idle_timeout = 0s":           {"[server]\nidle_timeout=\"0s\"\n", "server.idle_timeout = 0s"},
		"shutdown_delay < 0":          {"[server]\nshutdown_delay=\"-1s\"\n", "server.shutdown_delay = -1s"},
		"max_header_bytes = 0":        {"[server]\nmax_header_bytes=0\n", "server.max_header_bytes = 0"},
		"read_body_timeout = 0s":      {"[server]\nread_body_timeout=\"0s\"\n", "server.read_body_timeout = 0s"},
		"max_buffer_bytes = 0":        {"[server]\nmax_buffer_bytes=0\n", "server.max_buffer_bytes = 0"},
		"max_buffer_bytes < 0":        {"[server]\nmax_buffer_bytes=-1\n", "server.max_buffer_bytes = -1"},
		"store.op_timeout = 0s":       {"", "store.op_timeout = 0s"},
		"bus.max_open_conns = 0":      {"[bus]\nmax_open_conns=0\n", "bus.max_open_conns = 0"},
		"presence.op_timeout < 0":     {"[presence]\nop_timeout=\"-1s\"\n", "presence.op_timeout = -1s"},
		"presence.max_open_conns < 0": {"[presence]\nmax_open_conns=-3\n", "presence.max_open_conns = -3"},
		"online_delta = 0s":           {"[limits]\nonline_delta=\"0s\"\n", "limits.online_delta = 0s"},
		"message_ttl меньше секунды":  {"[limits]\nmessage_ttl=\"500ms\"\n", "limits.message_ttl = 500ms"},
		"rate_limit_pub_rps < 0":      {"[limits]\nrate_limit_pub_rps=-1\n", "limits.rate_limit_pub_rps = -1"},
		"rate_limit_sub_burst < 0":    {"[limits]\nrate_limit_sub_burst=-2\n", "limits.rate_limit_sub_burst = -2"},
		"reload_interval < 0 при both": {
			"[tenants]\nsource=\"both\"\ndsn=\"t.db\"\nreload_interval=\"-1s\"\n",
			"tenants.reload_interval = -1s",
		},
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

// Границы включительные там, где ноль осмыслен: пауза остановки в ноль
// означает «без паузы», нулевой порог частоты — умолчание ограничителя, а
// reload_interval при source = "config" не читается. Срок в одну секунду —
// нижняя допустимая граница message_ttl и channel_ttl.
func TestMeaningfulZeroesAreAccepted(t *testing.T) {
	for name, src := range map[string]string{
		"shutdown_delay = 0s":             "[server]\nshutdown_delay=\"0s\"\n",
		"rate_limit_pub_rps = 0":          "[limits]\nrate_limit_enabled=true\nrate_limit_pub_rps=0\n",
		"reload_interval = 0s при config": "[tenants]\nreload_interval=\"0s\"\n",
		"сроки ровно в секунду":           "[limits]\nmessage_ttl=\"1s\"\nchannel_ttl=\"1s\"\n",
		"max_channels_per_request = 1":    "[limits]\nmax_channels_per_request=1\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(rangesBase+src), noEnv)

			require.NoErrorf(t, err, "%s обязан приниматься: %v", name, err)
		})
	}
}

// limits.online_ttl не короче ожидания long-polling (ADR-0079): метку опроса
// продлевает только подписка, и при сроке короче ожидания метка живого клиента
// истекала бы посреди опроса. Отказ называет ключ, значение и причину; сама
// граница допустима.
func TestOnlineTTLShorterThanPollWaitIsRejected(t *testing.T) {
	_, _, err := Parse([]byte(rangesBase+"[limits]\nonline_ttl=\"39s\"\n"), noEnv)

	require.Errorf(t, err, "online_ttl короче ожидания long-polling обязан отвергаться")
	assert.Containsf(t, err.Error(), "limits.online_ttl = 39s", "отказ обязан называть ключ и значение: %v", err)
	assert.Containsf(t, err.Error(), "ожидания long-polling", "отказ обязан называть причину: %v", err)

	cfg, _, err := Parse([]byte(rangesBase+"[limits]\nonline_ttl=\"40s\"\n"), noEnv)

	require.NoErrorf(t, err, "online_ttl, равный ожиданию long-polling, обязан приниматься: %v", err)
	assert.Equalf(t, 40*time.Second, cfg.Limits.OnlineTTL.Duration(), "limits.online_ttl")
}

// bus.retention не короче потолка паузы переподключения шины (ADR-0080):
// процесс в разрыве возвращается к потоку через паузу, растущую до потолка, и
// при сроке короче поток обрезал бы его позицию раньше, чем он вернётся её
// дочитать. Отказ называет ключ, значение и причину; сама граница допустима.
// База — режим standalone с шиной local: граница проверяется и там, как
// op_timeout, — негодное значение не ждёт смены драйвера.
func TestBusRetentionShorterThanReconnectPauseIsRejected(t *testing.T) {
	_, _, err := Parse([]byte(rangesBase+"[bus]\nretention=\"29s\"\n"), noEnv)

	require.Errorf(t, err, "bus.retention короче потолка паузы переподключения обязан отвергаться")
	assert.Containsf(t, err.Error(), "bus.retention = 29s", "отказ обязан называть ключ и значение: %v", err)
	assert.Containsf(t, err.Error(), "паузы переподключения", "отказ обязан называть причину: %v", err)

	cfg, _, err := Parse([]byte(rangesBase+"[bus]\nretention=\"30s\"\n"), noEnv)

	require.NoErrorf(t, err, "bus.retention, равный потолку паузы переподключения, обязан приниматься: %v", err)
	assert.Equalf(t, 30*time.Second, cfg.Bus.Retention.Duration(), "bus.retention")
}

// Пути маршрутов различны попарно: два ключа с одним путём делают маршруты
// неразличимыми для роутера.
func TestEqualPathsAreRejected(t *testing.T) {
	_, _, err := Parse([]byte(rangesBase+"[paths]\nrest=\"/bitrix/pub/\"\n"), noEnv)

	require.Errorf(t, err, "paths.rest, совпавший с paths.pub, обязан отвергаться")
	assert.Containsf(
		t,
		err.Error(),
		`paths.pub и paths.rest совпадают ("/bitrix/pub/")`,
		"отказ обязан называть пару: %v",
		err,
	)
}

// server.instance_suffix входит в uid процесса — в вывод inspect -processes,
// ключи Redis и строку таблицы процессов (ADR-0019).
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

// Буфер писателя не меньше предела тела — общего и каждого арендатора: в
// меньший буфер сообщение предельного размера не помещалось бы рядом ни с
// одним другим, и соединение закрывалось бы переполнением буфера (ADR-0043).
// Потолок ловит опечатку лишним нулём.
func TestWriterBufferIsCheckedAgainstPayload(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"меньше limits.max_payload": {"[server]\nmax_buffer_bytes=1000\n[limits]\nmax_payload=2000\n",
			"server.max_buffer_bytes = 1000 меньше limits.max_payload = 2000"},
		"меньше max_payload арендатора": {"[server]\nmax_buffer_bytes=1048576\n" +
			"[[tenant]]\nid=\"a\"\nkey=\"k\"\nenabled=true\n[tenant.limits]\nmax_payload=2097152\n",
			`арендатор "a": limits.max_payload = 2097152 больше server.max_buffer_bytes = 1048576`},
		"выше потолка": {"[server]\nmax_buffer_bytes=10737418240\n", "server.max_buffer_bytes = 10737418240 больше потолка"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(rangesBase+c.src), noEnv)

			require.Errorf(t, err, "%s обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть ключ и значения: %v", err)
		})
	}

	_, _, err := Parse([]byte(rangesBase+"[server]\nmax_buffer_bytes=1048576\n[limits]\nmax_payload=1048576\n"), noEnv)
	assert.NoErrorf(t, err, "буфер, равный пределу тела, принимается: %v", err)
}
