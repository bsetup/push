package config

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Режим — это пресет трёх драйверов, а не отдельная ветка поведения
// (architecture.md §3.1). Пресет обязан подставляться только там, где драйвер
// не задан явно.
func TestModePresetFillsDriversWhenNotSet(t *testing.T) {
	cases := []struct {
		mode                 string
		store, bus, presence string
		extra                string
	}{
		{ModeStandalone, DriverSQLite, DriverLocal, DriverMemory, "[store]\ndsn = \"/tmp/s.db\"\n"},
		{ModeSingle, DriverSQLite, DriverRedis, DriverRedis,
			"[store]\ndsn = \"/tmp/s.db\"\n[bus]\ndsn = \"redis://h:6379/0\"\n[presence]\ndsn = \"redis://h:6379/0\"\n"},
		{ModeCluster, DriverRedis, DriverRedis, DriverRedis,
			"[store]\ndsn = \"redis://h:6379/0\"\n[bus]\ndsn = \"redis://h:6379/0\"\n[presence]\ndsn = \"redis://h:6379/0\"\n"},
	}

	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			src := "[server]\nmode = \"" + c.mode + "\"\n[security]\nkey = \"k\"\n" + c.extra

			cfg, _, err := Parse([]byte(src), noEnv)
			require.NoErrorf(t, err, "конфиг режима %s обязан разбираться", c.mode)

			assert.Equalf(t, c.store, cfg.Store.Name, "store.driver в режиме %s", c.mode)
			assert.Equalf(t, c.bus, cfg.Bus.Name, "bus.driver в режиме %s", c.mode)
			assert.Equalf(t, c.presence, cfg.Presence.Name, "presence.driver в режиме %s", c.mode)
		})
	}
}

// Точечно заданный драйвер сильнее пресета — иначе режим переставал бы быть
// набором умолчаний и становился жёсткой связкой.
func TestExplicitDriverBeatsModePreset(t *testing.T) {
	src := `
[server]
mode = "single"
[security]
key = "k"
[store]
driver = "memory"
[bus]
driver = "local"
[presence]
driver = "memory"
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)

	assert.Equalf(t, DriverMemory, cfg.Store.Name, "явный store.driver должен пережить пресет single")
	assert.Equalf(t, DriverLocal, cfg.Bus.Name, "явный bus.driver должен пережить пресет single")
	assert.Equalf(t, DriverMemory, cfg.Presence.Name, "явный presence.driver должен пережить пресет single")
}

// Значения из файла перекрывают умолчания схемы — слой 3 приоритета.
func TestFileValuesOverrideSchemaDefaults(t *testing.T) {
	src := `
[server]
mode = "standalone"
read_header_timeout = "9s"
max_header_bytes = 4096
[security]
key = "k"
algo = "sha256"
[paths]
sub = "/x/sub/"
[store]
dsn = "/tmp/s.db"
[limits]
max_payload = 42
online_ttl = "60s"
[log]
level = "debug"
format = "text"
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)

	assert.Equalf(t, 9*time.Second, cfg.Server.ReadHeaderTimeout.Duration(), "read_header_timeout из файла")
	assert.Equalf(t, 4096, cfg.Server.MaxHeaderBytes, "max_header_bytes из файла")
	assert.Equalf(t, "sha256", cfg.Security.Algo, "security.algo из файла")
	assert.Equalf(t, "/x/sub/", cfg.Paths.Sub, "paths.sub из файла")
	assert.Equalf(t, "/bitrix/pub/", cfg.Paths.Pub, "paths.pub не задан в файле — остаётся умолчанием")
	assert.Equalf(t, 42, cfg.Limits.MaxPayload, "limits.max_payload из файла")
	assert.Equalf(t, 60*time.Second, cfg.Limits.OnlineTTL.Duration(), "limits.online_ttl из файла")
	assert.Equalf(t, 10*time.Second, cfg.Limits.OnlineDelta.Duration(), "online_delta не задан — остаётся умолчанием")
	assert.Equalf(t, "debug", cfg.Log.Level, "log.level из файла")
	assert.Equalf(t, "text", cfg.Log.Format, "log.format из файла")
}

// Опечатка в имени ключа обязана быть ошибкой, а не тихо проигнорированной
// строкой: молча проигнорированный ключ — это настройка, которая не работает,
// а оператор уверен в обратном.
func TestUnknownKeyIsRejected(t *testing.T) {
	src := "[server]\nmode = \"standalone\"\nmodee = \"typo\"\n[security]\nkey = \"k\"\n[store]\ndsn = \"/tmp/s.db\"\n"

	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "неизвестный ключ обязан отклоняться")
	assert.Containsf(t, err.Error(), "modee", "ошибка обязана называть виновный ключ, иначе её нечем чинить: %v", err)
}

// TOML-файл со сломанным синтаксисом обязан давать ошибку разбора, а не панику
// и не молчаливые умолчания.
func TestBrokenTOMLIsRejected(t *testing.T) {
	_, _, err := Parse([]byte("[server\nmode = "), noEnv)

	require.Errorf(t, err, "битый TOML обязан отклоняться")
}

// Доверенные маршруты — pub и stat — защищены только сетевой изоляцией
// (NFR-21): ни подписи, ни ключа у публикующего они не спрашивают. Поэтому
// конфигурация, которую человек получает не думая, — умолчание без
// [[listener]], пресеты standalone и single (первый же — пакетный conffile)
// и пресет bitrix-env, — держит pub, rest и stat на loopback, а наружу слушает
// только sub (аудит П3-02). rest с ними же: в nginx из deployment.md §5 он
// проксируется в тот же upstream, что и pub.
//
// У пресета bitrix-env наружу не слушает никто: все его слушатели — на WS_HOST
// оригинала, по умолчанию 127.0.0.1, и браузер приходит к ним через nginx
// (П2-02); внутренний адрес задаёт оператор переменными окружения.
func TestShippedConfigurationsKeepTrustedRoutesOnLoopback(t *testing.T) {
	sources := map[string][]byte{"умолчание без [[listener]]": nil}
	for _, name := range []string{"standalone", "single", "bitrix-env"} {
		src, err := os.ReadFile(filepath.Join("..", "..", "configs", name+".toml"))
		require.NoErrorf(t, err, "пресет %s обязан читаться", name)
		sources[name] = src
	}
	// Conffile пакета (шаг 25) — тоже поставляемая конфигурация. У образа
	// своя, build/package/config/docker.toml: публикация в ней слушает все
	// адреса контейнера, а закрывает её публикация порта на 127.0.0.1 хоста —
	// её держит build/package.TestImageHasItsOwnConfigWithPublicationOpenInsideTheContainer.
	conffile, err := os.ReadFile(filepath.Join("..", "..", "build", "package", "config", "config.toml"))
	require.NoErrorf(t, err, "conffile пакета обязан читаться")
	sources["conffile пакета"] = conffile

	for name, src := range sources {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := Parse(src, env("BSPUSH_SECURITY_KEY", "k", "BSPUSH_STORE_DSN", "/tmp/s.db"))
			require.NoErrorf(t, err, "конфигурация %s обязана разбираться", name)

			var outward bool
			for _, l := range cfg.Listeners {
				host, _, err := net.SplitHostPort(l.Address)
				require.NoErrorf(t, err, "адрес слушателя %q", l.Address)
				loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
				for _, r := range l.Routes {
					if r != RouteSub {
						assert.Truef(t, loopback, "маршрут %s слушает %s — наружу, а должен на loopback", r, l.Address)
					}
				}
				if !loopback && slices.Contains(l.Routes, RouteSub) {
					outward = true
				}
			}
			if name == "bitrix-env" {
				assert.Falsef(t, outward, "у bitrix-env все слушатели — на WS_HOST, по умолчанию loopback: %+v", cfg.Listeners)
				return
			}
			assert.Truef(
				t,
				outward,
				"подписка обязана слушать не только loopback: браузеру нужен sub, слушатели: %+v",
				cfg.Listeners,
			)
		})
	}
}

// Доверенный прокси вправе назвать адрес клиента, и клиент из доверенной сети
// подменяет X-Forwarded-For: адрес в журнале, ключ ограничителя частоты и
// предел соединений на адрес. Пресет, доверяющий сети шире одного адреса
// (cluster — 10.0.0.0/8 как пример), обязан сказать над списком, что в нём
// место адресам прокси, а не всей сети (решение заказчика по СК-30).
func TestShippedPresetsWarnAboutWideTrustedProxyNetworks(t *testing.T) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	var wide int
	for _, path := range presets {
		src, err := os.ReadFile(path)
		require.NoErrorf(t, err, "пресет %s", path)
		cfg, _, err := Parse(
			src,
			env("BSPUSH_SECURITY_KEY", key32, "BSPUSH_TENANT_0_KEY", key32, "BSPUSH_TENANT_1_KEY", key32,
				"BSPUSH_LISTENER_0_TLS_CERT_FILE", "", "BSPUSH_LISTENER_0_TLS_KEY_FILE", ""),
		)
		require.NoErrorf(t, err, "пресет %s разбирается", path)

		var network bool
		for _, s := range cfg.Security.TrustedProxies {
			_, n, err := net.ParseCIDR(s)
			require.NoErrorf(t, err, "trusted_proxies %q", s)
			ones, bits := n.Mask.Size()
			network = network || ones < bits
		}
		if !network {
			continue
		}
		wide++
		before, _, found := strings.Cut(string(src), "\ntrusted_proxies =")
		require.Truef(t, found, "%s: trusted_proxies не найден строкой файла", path)
		lines := strings.Split(before, "\n")
		var comment []string
		for i := len(lines) - 1; i >= 0 && strings.HasPrefix(lines[i], "#"); i-- {
			comment = append(comment, lines[i])
		}
		text := strings.Join(comment, " ")
		assert.Containsf(t, text, "X-Forwarded-For", "%s: над trusted_proxies нет предупреждения о подмене заголовка", path)
		assert.Containsf(t, text, "не вся сеть", "%s: предупреждение обязано сказать, что в списке — прокси, а не сеть", path)
	}
	assert.Positivef(t, wide, "пресет cluster доверяет сети 10.0.0.0/8 — проверять было что")
}
