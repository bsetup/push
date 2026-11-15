package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/version"
)

// NFR-30: подкоманда version печатает версию сборки. Подстановку значения из
// -ldflags проверяет прогон собранного бинаря — внутри
// go test версия всегда фолбэк "dev".
func TestVersionPrintsBuildVersion(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"version"}, &out, &errOut)

	require.Zerof(t, code, "version обязан завершаться нулём, stderr: %q", errOut.String())
	assert.Equalf(t, version.String()+"\n", out.String(), "version обязан печатать ровно версию сборки")
}

// config на всех трёх поставляемых пресетах завершается без
// ошибок и печатает выбранный пресет. Шаблоны без ключа проверяются с
// BSPUSH_TENANT_DEFAULT_KEY — без него они намеренно не проходят (ADR-0006).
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
				t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "тестовый-ключ")
			}
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", filepath.Join("..", "..", "configs", c.file)}, &out, &errOut)

			require.Zerof(t, code, "config на %s обязан проходить, stderr: %q", c.file, errOut.String())
			assert.Containsf(
				t,
				out.String(),
				"режим: "+c.mode,
				"config обязан печатать выбранный пресет, вывод: %q",
				out.String(),
			)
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

// mode = "cluster" со store.driver = "sqlite" отклоняется с
// понятной ошибкой — история осталась бы локальной у каждого узла.
func TestClusterWithSqliteStoreIsRejected(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "cluster"
[[tenant]]
id = "default"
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
[[tenant]]
id = "default"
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
	assert.Containsf(
		t,
		errOut.String(),
		"предупреждение",
		"предупреждения валидатора обязаны печататься: %q",
		errOut.String(),
	)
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

// oneTenant — единственный арендатор с коротким ключом: арендаторы только
// явные (ADR-0067), и конфигурация без [[tenant]] не проходит config. Таблица
// TOML идёт первой или перед заголовком другой таблицы: ключи после неё
// достались бы арендатору.
const oneTenant = "[[tenant]]\nid = \"default\"\nkey = \"k\"\n"

func writeConfig(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoErrorf(t, os.WriteFile(path, []byte(src), 0o600), "запись тестового конфига")
	return path
}

// Просьба о подсказке — не ошибка: -h, --help и help завершаются нулём и
// печатают подсказку в stdout, откуда её читают через less.
func TestHelpExitsZero(t *testing.T) {
	path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n")
	cases := map[string]struct {
		args []string
		want string
	}{
		"-h":                {[]string{"-h"}, "использование"},
		"--help":            {[]string{"--help"}, "использование"},
		"help":              {[]string{"help"}, "использование"},
		"help config":       {[]string{"help", "config"}, "bsetup-pushd config [флаги]"},
		"config -h":         {[]string{"config", "-h"}, "bsetup-pushd config [флаги]"},
		"inspect -help":     {[]string{"inspect", "-help"}, "-processes"},
		"serve --help":      {[]string{"serve", "--help"}, "bsetup-pushd serve [флаги]"},
		"help reload":       {[]string{"help", "reload"}, "bsetup-pushd reload [флаги]"},
		"config -config -h": {[]string{"config", "-config", path, "-h"}, "bsetup-pushd config [флаги]"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer

			code := run(c.args, &out, &errOut)

			require.Zerof(t, code, "%s обязан завершаться нулём, stderr: %q", name, errOut.String())
			assert.Containsf(t, out.String(), c.want, "%s печатает подсказку в stdout: %q", name, out.String())
		})
	}
}

// Лишний позиционный аргумент — опечатка, а не то, что можно молча
// пропустить: «config -config a.toml b.toml» иначе проверял бы только первый
// файл. Отказ — кодом 2, как у неизвестной подкоманды и флага.
func TestExtraArgumentsAreRefused(t *testing.T) {
	path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n")
	// serve с лишним аргументом, проглоченным молча, запустился бы; хранилище
	// на месте каталога валит такой запуск сразу, и тест не повисает.
	broken := writeConfig(
		t,
		fmt.Sprintf(oneTenant+"[store]\ndsn = %q\n[observability]\naddress = \"\"\n", t.TempDir()),
	)
	cases := map[string][]string{
		"version":      {"version", "лишний"},
		"config":       {"config", "-config", path, "лишний"},
		"inspect":      {"inspect", "-config", path, "-processes", "лишний"},
		"serve":        {"serve", "-config", broken, "лишний"},
		"help":         {"help", "config", "лишний"},
		"help чего-то": {"help", "лишний"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer

			code := run(args, &out, &errOut)

			require.Equalf(t, 2, code, "%v обязан отказывать кодом 2, stdout: %q", args, out.String())
			assert.Containsf(t, errOut.String(), `"лишний"`, "отказ обязан называть лишний аргумент: %q", errOut.String())
		})
	}
}

// Неизвестный флаг — тоже ошибка использования, код 2.
func TestUnknownFlagIsUsageError(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-конфиг", "x"}, &out, &errOut)

	require.Equalf(t, 2, code, "неизвестный флаг — код 2, stderr: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "-конфиг", "отказ обязан называть флаг: %q", errOut.String())
}
