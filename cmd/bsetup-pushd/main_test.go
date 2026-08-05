package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/version"
)

// NFR-30: подкоманда version печатает версию сборки. Подстановку значения из
// -ldflags проверяет прогон собранного бинаря (критерий шага 1) — внутри
// go test версия всегда фолбэк "dev".
func TestVersionPrintsBuildVersion(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"version"}, &out, &errOut)

	require.Zerof(t, code, "version обязан завершаться нулём, stderr: %q", errOut.String())
	assert.Equalf(t, version.String()+"\n", out.String(), "version обязан печатать ровно версию сборки")
}

// Критерий шага 1: config на всех трёх поставляемых пресетах завершается без
// ошибок и печатает выбранный пресет. Шаблоны без ключа проверяются с
// BSPUSH_SECURITY_KEY — без него они намеренно не проходят (ADR-0006).
func TestShippedConfigsPassConfigSubcommand(t *testing.T) {
	cases := []struct {
		file     string
		needsKey bool
		mode     string
	}{
		{"standalone.toml", true, "standalone"},
		{"dev.toml", false, "standalone"},
		{"bitrix-env.toml", true, "standalone"},
	}

	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			if c.needsKey {
				t.Setenv("BSPUSH_SECURITY_KEY", "тестовый-ключ")
			}
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", filepath.Join("..", "..", "configs", c.file)}, &out, &errOut)

			require.Zerof(t, code, "config на %s обязан проходить, stderr: %q", c.file, errOut.String())
			assert.Containsf(t, out.String(), "режим: "+c.mode, "config обязан печатать выбранный пресет, вывод: %q", out.String())
		})
	}
}

// config печатает итоговый набор драйверов — то, что фактически разрешилось
// из четырёх слоёв приоритета, а не то, что записано в файле (FR-49).
func TestConfigPrintsResolvedDrivers(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", filepath.Join("..", "..", "configs", "dev.toml")}, &out, &errOut)

	require.Zerof(t, code, "config на dev.toml обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "store: sqlite", "итоговый драйвер store, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "bus: local", "итоговый драйвер bus, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "presence: memory", "итоговый драйвер presence, вывод: %q", out.String())
}

// Критерий шага 1: mode = "cluster" со store.driver = "sqlite" отклоняется с
// понятной ошибкой — история осталась бы локальной у каждого узла.
func TestClusterWithSqliteStoreIsRejected(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "cluster"
[security]
key = "k"
[store]
driver = "sqlite"
dsn = "/tmp/s.db"
[bus]
dsn = "redis://h:6379/0"
[presence]
dsn = "redis://h:6379/0"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.NotZerof(t, code, "cluster со sqlite обязан отклоняться, stdout: %q", out.String())
	assert.Containsf(t, errOut.String(), "cluster", "ошибка обязана называть режим: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "sqlite", "ошибка обязана называть драйвер: %q", errOut.String())
}

// Предупреждения валидатора не блокируют config, но обязаны быть видны.
func TestConfigPrintsWarningsWithoutFailing(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "standalone"
[security]
key = "k"
[store]
driver = "memory"
[bus]
driver = "redis"
dsn = "redis://h:6379/0"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "предупреждения не должны менять код выхода, stderr: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "предупреждение", "предупреждения валидатора обязаны печататься: %q", errOut.String())
}

func TestConfigWithoutConfigFlagFails(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"config"}, &out, &errOut)

	require.NotZerof(t, code, "config без -config обязан отказывать")
	assert.Containsf(t, errOut.String(), "-config", "отказ обязан называть недостающий флаг: %q", errOut.String())
}

func TestUnknownSubcommandFails(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"frobnicate"}, &out, &errOut)

	require.NotZerof(t, code, "неизвестная подкоманда обязана отказывать")
	assert.Containsf(t, errOut.String(), "frobnicate", "отказ обязан называть виновную подкоманду: %q", errOut.String())
}

func TestNoArgumentsShowUsage(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run(nil, &out, &errOut)

	require.NotZerof(t, code, "запуск без подкоманды обязан отказывать")
	assert.Containsf(t, errOut.String(), "использование", "отказ обязан показывать подсказку: %q", errOut.String())
}

func TestServeFailsOnUnreadableConfig(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"serve", "-config", filepath.Join(t.TempDir(), "нет.toml")}, &out, &errOut)

	require.NotZerof(t, code, "serve с нечитаемым конфигом обязан отказывать")
	assert.Containsf(t, errOut.String(), "serve", "отказ обязан приходить от serve: %q", errOut.String())
}

func writeConfig(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoErrorf(t, os.WriteFile(path, []byte(src), 0o600), "запись тестового конфига")
	return path
}
