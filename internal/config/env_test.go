package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const minimalSrc = "[security]\nkey = \"from-file\"\n[store]\ndsn = \"/tmp/s.db\"\n"

func TestEnvNameDerivation(t *testing.T) {
	assert.Equal(t, "BSPUSH_SERVER_MODE", envName("server", "mode"))
	assert.Equal(t, "BSPUSH_LIMITS_MAX_PAYLOAD", envName("limits", "max_payload"))
	assert.Equalf(t, "BSPUSH_LISTENER_0_ADDRESS", envName("listener", "0", "address"),
		"элемент массива адресуется индексом на месте имени массива")
	assert.Equal(t, "BSPUSH_TENANT_1_LIMITS_CHANNEL_TTL", envName("tenant", "1", "limits", "channel_ttl"))
	assert.Equal(t, "BSPUSH_LISTENER_2_TLS_CERT_FILE", envName("listener", "2", "tls", "cert_file"))
}

// Переменная окружения — слой 4, самый высокий: она перекрывает и умолчание, и
// значение из файла (docs/configuration.md §6).
func TestEnvOverridesFileValues(t *testing.T) {
	cfg, _, err := Parse([]byte(minimalSrc+"[log]\nlevel = \"info\"\n"), env(
		"BSPUSH_SERVER_MODE", "single",
		"BSPUSH_LOG_LEVEL", "debug",
		"BSPUSH_LIMITS_MAX_PAYLOAD", "777",
		"BSPUSH_LIMITS_ONLINE_TTL", "45s",
		"BSPUSH_OBSERVABILITY_PPROF_ENABLED", "true",
		"BSPUSH_BUS_DSN", "redis://h:6379/1",
		"BSPUSH_PRESENCE_DSN", "redis://h:6379/1",
	))
	require.NoError(t, err)

	assert.Equalf(t, ModeSingle, cfg.Server.Mode, "строковый ключ из окружения")
	assert.Equalf(t, "debug", cfg.Log.Level, "окружение перекрывает значение файла")
	assert.Equalf(t, 777, cfg.Limits.MaxPayload, "целочисленный ключ из окружения")
	assert.Equalf(t, 45*time.Second, cfg.Limits.OnlineTTL.Duration(), "длительность из окружения")
	assert.Truef(t, cfg.Observability.PprofEnabled, "булев ключ из окружения")
}

// Срок операции и предел пула задаются у каждого порта отдельно — файлом и
// окружением, как и адрес подключения: хранилище и присутствие бывают на
// разных СУБД (П5-02, П4-06).
func TestDriverPoolAndTimeoutComeFromFileAndEnv(t *testing.T) {
	src := "[security]\nkey = \"k\"\n[store]\ndsn = \"/tmp/s.db\"\nop_timeout = \"2s\"\nmax_open_conns = 8\n"

	cfg, _, err := Parse([]byte(src), env(
		"BSPUSH_PRESENCE_OP_TIMEOUT", "750ms",
		"BSPUSH_PRESENCE_MAX_OPEN_CONNS", "4",
		"BSPUSH_BUS_OP_TIMEOUT", "3s",
		"BSPUSH_BUS_MAX_OPEN_CONNS", "6",
	))
	require.NoErrorf(t, err, "конфигурация со сроками и пулами из файла и окружения обязана разбираться")

	assert.Equalf(t, 2*time.Second, cfg.Store.OpTimeout.Duration(), "store.op_timeout из файла")
	assert.Equalf(t, 8, cfg.Store.MaxOpenConns, "store.max_open_conns из файла")
	assert.Equalf(t, 750*time.Millisecond, cfg.Presence.OpTimeout.Duration(), "presence.op_timeout из окружения")
	assert.Equalf(t, 4, cfg.Presence.MaxOpenConns, "presence.max_open_conns из окружения")
	assert.Equalf(t, 3*time.Second, cfg.Bus.OpTimeout.Duration(), "bus.op_timeout из окружения")
	assert.Equalf(t, 6, cfg.Bus.MaxOpenConns, "bus.max_open_conns из окружения")
}

// Списки-скаляры передаются строкой через запятую без пробелов.
func TestEnvParsesScalarLists(t *testing.T) {
	cfg, _, err := Parse([]byte(minimalSrc), env(
		"BSPUSH_SECURITY_TRUSTED_PROXIES", "10.0.0.0/8,192.168.0.0/16",
		"BSPUSH_OBSERVABILITY_PPROF_ALLOW", "127.0.0.1/32",
	))
	require.NoError(t, err)

	assert.Equalf(t, []string{"10.0.0.0/8", "192.168.0.0/16"}, cfg.Security.TrustedProxies,
		"список CIDR из окружения")
	assert.Equalf(t, []string{"127.0.0.1/32"}, cfg.Observability.PprofAllow,
		"список из одного элемента тоже разбирается")
}

// Драйвер, заданный окружением, обязан выигрывать у пресета режима — иначе
// переопределение через окружение работало бы не для всех ключей одинаково.
func TestEnvDriverBeatsModePreset(t *testing.T) {
	cfg, _, err := Parse([]byte(minimalSrc), env(
		"BSPUSH_SERVER_MODE", "cluster",
		"BSPUSH_STORE_DRIVER", "postgres",
		"BSPUSH_STORE_DSN", "postgres://h/db",
		"BSPUSH_BUS_DSN", "redis://h:6379/0",
		"BSPUSH_PRESENCE_DSN", "redis://h:6379/0",
	))
	require.NoError(t, err)

	assert.Equalf(t, DriverPostgres, cfg.Store.Name,
		"драйвер из окружения сильнее пресета cluster, который подставил бы redis")
	assert.Equalf(t, DriverRedis, cfg.Bus.Name, "не заданный явно драйвер всё ещё берётся из пресета")
}

// Элементы [[listener]] и [[tenant]] переопределяются по индексу.
func TestEnvOverridesArrayElementsByIndex(t *testing.T) {
	src := `
[security]
key = "k"
[store]
dsn = "/tmp/s.db"

[[listener]]
address = "127.0.0.1:1"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:2"
routes = ["pub"]
`
	cfg, _, err := Parse([]byte(src), env(
		"BSPUSH_LISTENER_1_ADDRESS", "0.0.0.0:9999",
		"BSPUSH_LISTENER_1_ROUTES", "pub,rest,stat",
	))
	require.NoError(t, err)

	require.Len(t, cfg.Listeners, 2)
	assert.Equalf(t, "127.0.0.1:1", cfg.Listeners[0].Address, "нулевой слушатель не тронут")
	assert.Equalf(t, "0.0.0.0:9999", cfg.Listeners[1].Address, "первый слушатель переопределён по индексу")
	assert.Equalf(t, []string{"pub", "rest", "stat"}, cfg.Listeners[1].Routes, "список маршрутов из окружения")
}

// Количество слушателей и арендаторов задаёт только файл: переменная с
// индексом за границей массива обязана игнорироваться, а не создавать элемент
// с наполовину заданными полями.
func TestEnvIndexBeyondArrayIsIgnored(t *testing.T) {
	src := minimalSrc + "\n[[listener]]\naddress = \"127.0.0.1:1\"\nroutes = [\"sub\"]\n"

	cfg, _, err := Parse([]byte(src), env("BSPUSH_LISTENER_7_ADDRESS", "0.0.0.0:9999"))
	require.NoError(t, err)

	require.Lenf(t, cfg.Listeners, 1, "переменная с несуществующим индексом не должна добавлять слушателя")
	assert.Equal(t, "127.0.0.1:1", cfg.Listeners[0].Address)
}

// Ключ подписи переопределяется тем же слоем BSPUSH_, что и любой другой ключ.
// Имя BX_PUSH_SECURITY_KEY, под которым bitrix-env отдаёт ключ Apache, не
// читается вовсе (ADR-0065): ни поверх файла, ни вместо пустого ключа.
func TestSecurityKeyPrecedence(t *testing.T) {
	t.Run("файл, когда переменной нет", func(t *testing.T) {
		cfg, _, err := Parse([]byte(minimalSrc), noEnv)
		require.NoError(t, err)
		assert.Equal(t, "from-file", cfg.Security.Key)
	})

	t.Run("BSPUSH_SECURITY_KEY перекрывает файл", func(t *testing.T) {
		cfg, _, err := Parse([]byte(minimalSrc), env("BSPUSH_SECURITY_KEY", "explicit"))
		require.NoError(t, err)
		assert.Equalf(t, "explicit", cfg.Security.Key, "переменная окружения сильнее файла")
	})

	t.Run("BX_PUSH_SECURITY_KEY не перекрывает файл", func(t *testing.T) {
		cfg, _, err := Parse([]byte(minimalSrc), env("BX_PUSH_SECURITY_KEY", "from-bitrix-env"))
		require.NoError(t, err)
		assert.Equalf(t, "from-file", cfg.Security.Key,
			"старое имя переменной ключа подписи не действует (ADR-0065)")
	})

	t.Run("BX_PUSH_SECURITY_KEY не заменяет пустой ключ", func(t *testing.T) {
		_, _, err := Parse([]byte("[store]\ndsn = \"/tmp/s.db\"\n"), env("BX_PUSH_SECURITY_KEY", "from-bitrix-env"))
		require.Errorf(t, err,
			"без security.key и BSPUSH_SECURITY_KEY конфигурация отвергается (ADR-0006), старое имя её не спасает")
		assert.Containsf(t, err.Error(), "NFR-18", "отказ называет причину: %v", err)
	})
}

// Нечисловое значение там, где ожидается число, обязано быть ошибкой: молча
// подставленный ноль означал бы, например, нулевой лимит размера тела.
func TestEnvRejectsMalformedValue(t *testing.T) {
	_, _, err := Parse([]byte(minimalSrc), env("BSPUSH_LIMITS_MAX_PAYLOAD", "много"))

	require.Errorf(t, err, "нечисловое значение обязано отклоняться")
	assert.Containsf(t, err.Error(), "BSPUSH_LIMITS_MAX_PAYLOAD",
		"ошибка обязана называть переменную, иначе её нечем чинить: %v", err)
}

func TestEnvRejectsMalformedDuration(t *testing.T) {
	_, _, err := Parse([]byte(minimalSrc), env("BSPUSH_LIMITS_ONLINE_TTL", "вечность"))

	require.Errorf(t, err, "неразбираемая длительность обязана отклоняться")
	assert.Containsf(t, err.Error(), "BSPUSH_LIMITS_ONLINE_TTL", "ошибка обязана называть переменную: %v", err)
}

// Слушатели по умолчанию подставляются до окружения: BSPUSH_LISTENER_<n>_*
// действует и на конфигурацию без [[listener]] в файле (П8-08). До шага 22
// умолчание подставлялось после окружения, и переменная молча пропадала.
func TestEnvOverridesDefaultListeners(t *testing.T) {
	cfg, _, err := Parse([]byte(minimalSrc), env(
		"BSPUSH_LISTENER_0_ADDRESS", "127.0.0.1:18080",
		"BSPUSH_LISTENER_1_ROUTES", "pub,stat",
	))
	require.NoError(t, err)

	require.Lenf(t, cfg.Listeners, 2, "умолчание — пара слушателей: %+v", cfg.Listeners)
	assert.Equalf(t, "127.0.0.1:18080", cfg.Listeners[0].Address, "адрес подписки из окружения")
	assert.Equalf(t, []string{"sub"}, cfg.Listeners[0].Routes, "маршруты подписки — умолчание")
	assert.Equalf(t, "127.0.0.1:9010", cfg.Listeners[1].Address, "адрес доверенных маршрутов — умолчание")
	assert.Equalf(t, []string{"pub", "stat"}, cfg.Listeners[1].Routes, "маршруты второго слушателя из окружения")
}
