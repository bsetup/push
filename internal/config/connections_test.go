package config

import (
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
// файла, и из окружения, как поарендные сроки (П8-09).
func TestTenantConnectionLimitsAreRejected(t *testing.T) {
	for _, key := range []string{"max_connections", "max_connections_per_addr"} {
		t.Run("файл "+key, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\n" + key + " = 10\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "tenant.limits.%s обязан отвергаться", key)
			assert.Containsf(t, err.Error(), "tenant[0].limits."+key+": предел соединений задаётся только общей секцией",
				"отказ обязан называть ключ и причину: %v", err)
		})
	}

	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n"),
		env("BSPUSH_TENANT_0_LIMITS_MAX_CONNECTIONS_PER_ADDR", "3"))
	require.Errorf(t, err, "поарендный предел адреса из окружения обязан отвергаться")
	assert.Containsf(t, err.Error(), "tenant[0].limits.max_connections_per_addr", "отказ обязан называть ключ: %v", err)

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
