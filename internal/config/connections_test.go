package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Пределы одновременных соединений подписки — limits.max_connections и
// limits.max_connections_per_addr (ADR-0056): ноль — без предела и умолчание,
// значение одно на процесс.

// Без ключей в файле предела нет ни на процесс, ни на адрес: у оригинала его
// не было, и включение защиты в момент миграции меняло бы принимаемый трафик
// без решения эксплуатанта — тот же довод, что у ограничителя частоты
// (ADR-0018).
func TestConnectionLimitsAreOffByDefault(t *testing.T) {
	cfg, _, err := Parse([]byte(minimalSrc), noEnv)
	require.NoErrorf(t, err, "минимальный конфиг обязан разбираться: %v", err)

	assert.Zerof(t, cfg.Limits.MaxConnections, "limits.max_connections по умолчанию — 0, без предела")
	assert.Zerof(t, cfg.Limits.MaxConnectionsPerAddr, "limits.max_connections_per_addr по умолчанию — 0, без предела")
}

// Ключи задаются файлом и перекрываются окружением, как любой ключ [limits]
// (docs/configuration.md §6).
func TestConnectionLimitsComeFromFileAndEnv(t *testing.T) {
	src := minimalSrc + "[limits]\nmax_connections = 5000\nmax_connections_per_addr = 50\n"

	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoErrorf(t, err, "пределы соединений из файла обязаны приниматься: %v", err)
	assert.Equalf(t, 5000, cfg.Limits.MaxConnections, "limits.max_connections из файла")
	assert.Equalf(t, 50, cfg.Limits.MaxConnectionsPerAddr, "limits.max_connections_per_addr из файла")

	cfg, _, err = Parse([]byte(src), env(
		"BSPUSH_LIMITS_MAX_CONNECTIONS", "7000",
		"BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR", "70",
	))
	require.NoErrorf(t, err, "пределы соединений из окружения обязаны приниматься: %v", err)
	assert.Equalf(t, 7000, cfg.Limits.MaxConnections, "BSPUSH_LIMITS_MAX_CONNECTIONS перекрывает файл")
	assert.Equalf(t, 70, cfg.Limits.MaxConnectionsPerAddr, "BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR перекрывает файл")
}

// Отрицательный предел — опечатка, а не «без предела»: без предела — это ноль.
// Отказ при старте называет ключ и значение (ADR-0035: явный отказ вместо
// неработающей конфигурации).
func TestNegativeConnectionLimitsAreRejected(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"max_connections < 0":          {"[limits]\nmax_connections = -1\n", "limits.max_connections = -1"},
		"max_connections_per_addr < 0": {"[limits]\nmax_connections_per_addr = -3\n", "limits.max_connections_per_addr = -3"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(minimalSrc+c.src), noEnv)

			require.Errorf(t, err, "%s обязан отвергаться при старте", name)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть ключ и значение: %v", err)
		})
	}

	_, _, err := Parse([]byte(minimalSrc), env("BSPUSH_LIMITS_MAX_CONNECTIONS", "-5"))
	require.Errorf(t, err, "отрицательный предел из окружения обязан отвергаться так же, как из файла")
	assert.Containsf(t, err.Error(), "limits.max_connections = -5", "отказ обязан называть ключ и значение: %v", err)
}

// Места считаются на процесс и на адрес, а не на арендатора: поарендное
// значение принималось бы и не действовало, поэтому оно отвергается — и из
// файла, и из окружения, как поарендные сроки.
func TestTenantConnectionLimitsAreRejected(t *testing.T) {
	for _, key := range []string{"max_connections", "max_connections_per_addr"} {
		t.Run("файл "+key, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\n" + key + " = 10\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "tenant.limits.%s обязан отвергаться", key)
			assert.Containsf(t, err.Error(), `арендатор "a": limits.`+key+": предел соединений задаётся только общей секцией",
				"отказ обязан называть ключ и причину: %v", err)
		})
	}

	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n"),
		env("BSPUSH_TENANT_A_LIMITS_MAX_CONNECTIONS_PER_ADDR", "3"))
	require.Errorf(t, err, "поарендный предел адреса из окружения обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "a": limits.max_connections_per_addr`,
		"отказ обязан называть ключ: %v", err)

	cfg, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[limits]\nmax_connections = 100\n"+
		"[[tenant]]\nid = \"a\"\nkey = \"k\"\n"), noEnv)
	require.NoErrorf(t, err, "унаследованный предел — не поарендный: %v", err)
	assert.Equalf(t, 100, cfg.TenantList[0].Limits.MaxConnections, "общий предел наследуется как есть")
}

// Предел адреса не меньше предела процесса не действует: один адрес и так не
// займёт больше мест, чем есть у процесса. Конфигурация рабочая, но почти
// наверняка не та, что задумана, — предупреждение, а не отказ.
func TestConnectionLimitPerAddrNotBelowProcessIsWarned(t *testing.T) {
	cases := []struct {
		name   string
		limits string
		warned bool
	}{
		{"адрес равен процессу", "max_connections = 10\nmax_connections_per_addr = 10\n", true},
		{"адрес больше процесса", "max_connections = 10\nmax_connections_per_addr = 11\n", true},
		{"адрес меньше процесса", "max_connections = 10\nmax_connections_per_addr = 9\n", false},
		{"предела процесса нет", "max_connections_per_addr = 9\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, warnings, err := Parse([]byte(minimalSrc+"[limits]\n"+c.limits), noEnv)
			require.NoErrorf(t, err, "предупреждение не блокирует старт: %v", err)

			assert.Equalf(t, c.warned, containsSubstring(warnings, "предел адреса не действует"),
				"предупреждение о пределе адреса при %q, получено: %v", c.limits, warnings)
		})
	}
}

// addrLimitBehindProxy — признак предупреждения о пределе адреса без
// доверенных прокси.
const addrLimitBehindProxy = "при пустом security.trusted_proxies"

// Предел адреса при пустом security.trusted_proxies: за обратным прокси адрес
// у всех клиентов один — адрес прокси, и предел адреса становится пределом
// всего портала (ADR-0056, «Последствия»). Отказом это не сделано: на прямом
// слушателе без прокси доверенные сети не нужны.
func TestConnectionLimitPerAddrWithoutTrustedProxiesIsWarned(t *testing.T) {
	cases := []struct {
		name    string
		proxies string
		perAddr int
		want    string // подстрока предупреждения; пусто — предупреждения нет
	}{
		{"предел адреса без доверенных прокси", "[]", 50, "limits.max_connections_per_addr = 50 " + addrLimitBehindProxy},
		{"предел адреса за доверенным прокси", `["127.0.0.1/32"]`, 50, ""},
		{"предела адреса нет", "[]", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := fmt.Sprintf(oneTenant+"[security]\ntrusted_proxies = %s\n[store]\ndsn = \"/tmp/s.db\"\n"+
				"[limits]\nmax_connections_per_addr = %d\n", c.proxies, c.perAddr)

			_, warnings, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "предупреждение не блокирует старт: %v", err)
			if c.want == "" {
				assert.Falsef(t, containsSubstring(warnings, addrLimitBehindProxy),
					"%s: предупреждать не о чем, получено: %v", c.name, warnings)
				return
			}
			assert.Truef(t, containsSubstring(warnings, c.want), "ожидалось предупреждение %q, получено: %v", c.want, warnings)
		})
	}
}

// Поставляемые пресеты предела адреса не включают (ADR-0056) и о нём не
// предупреждают. Включивший его переменной окружения получает предупреждение
// там, где доверенных прокси нет (standalone, single, dev), и не получает за
// сетью прокси (cluster) и за доверенным nginx — у conffile пакета с
// фрагментом bitrix-env.
func TestShippedPresetsWarnAboutAddrLimitOnlyWithoutTrustedProxies(t *testing.T) {
	// Ожидание записано по имени пресета, а не выведено из его trusted_proxies:
	// иначе тест повторял бы проверку валидатора и не держал обещание выше.
	// Новый пресет без строки здесь — провал: его ожидание решается явно.
	warnsWithAddrLimit := map[string]bool{
		"cluster.toml":    false, // доверенная сеть прокси 10.0.0.0/8
		"dev.toml":        true,
		"single.toml":     true,
		"standalone.toml": true,
	}
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoErrorf(t, err, "поиск пресетов configs/*.toml: %v", err)
	names := make([]string, 0, len(presets))
	for _, path := range presets {
		names = append(names, filepath.Base(path))
	}
	require.ElementsMatchf(t, slices.Collect(maps.Keys(warnsWithAddrLimit)), names,
		"таблица ожиданий обязана перечислять ровно пресеты configs/*.toml, найдены: %v", names)
	base := []string{"BSPUSH_TENANT_DEFAULT_KEY", key32,
		"BSPUSH_TENANT_PORTAL_A_KEY", key32, "BSPUSH_TENANT_PORTAL_B_KEY", key32,
		"BSPUSH_LISTENER_0_TLS_CERT_FILE", "", "BSPUSH_LISTENER_0_TLS_KEY_FILE", ""}
	for _, path := range presets {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(path)
			require.NoErrorf(t, err, "пресет %s", path)

			_, warnings, err := Parse(src, env(base...))
			require.NoErrorf(t, err, "пресет %s разбирается", path)
			assert.Falsef(t, containsSubstring(warnings, addrLimitBehindProxy),
				"пресет с выключенным пределом адреса не предупреждает о нём, получено: %v", warnings)

			cfg, warnings, err := Parse(src, env(append(base, "BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR", "50")...))
			require.NoErrorf(t, err, "пресет %s с пределом адреса разбирается", path)
			assert.Equalf(t, warnsWithAddrLimit[name], containsSubstring(warnings, addrLimitBehindProxy),
				"пресет %s с пределом адреса: ожидалось предупреждение — %t, trusted_proxies %v, получено: %v",
				name, warnsWithAddrLimit[name], cfg.Security.TrustedProxies, warnings)
		})
	}

	// Фрагмент bitrix-env — не пресет: его собирает LoadFS поверх conffile
	// пакета, и доверенный nginx на 127.0.0.1 приходит из них же.
	t.Run("conffile пакета с фрагментом bitrix-env", func(t *testing.T) {
		conffile, err := os.ReadFile(filepath.Join("..", "..", "build", "package", "config", "config.toml"))
		require.NoErrorf(t, err, "conffile пакета обязан читаться")
		fragment, err := os.ReadFile(filepath.Join("..", "..", "configs", "conf.d", "bitrix-env.toml"))
		require.NoErrorf(t, err, "фрагмент bitrix-env обязан читаться")
		fsys := layout("config.toml", string(conffile), "tenants.d/default.toml", defaultTenant(key32),
			"conf.d/bitrix-env.toml", string(fragment))

		cfg, warnings, err := LoadFS(fsys, mainFile, env("BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR", "50"), nil)

		require.NoErrorf(t, err, "conffile пакета с фрагментом bitrix-env и пределом адреса собирается")
		assert.Equalf(t, 50, cfg.Limits.MaxConnectionsPerAddr, "предел адреса включён переменной")
		assert.Equalf(t, []string{"127.0.0.1/32"}, cfg.Security.TrustedProxies, "nginx этой машины — доверенный прокси")
		assert.Falsef(t, containsSubstring(warnings, addrLimitBehindProxy),
			"за доверенным nginx предел адреса не предупреждает, получено: %v", warnings)
	})
}
