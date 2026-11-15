package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitCommand достаёт из systemd-юнита поставки командную строку по имени
// ключа. Юнит лежит в build/package и в состав пакета входит как есть, а
// проверять его здесь нужно потому, что подкоманды и флаги знает только
// cmd/bsetup-pushd: разъехавшийся ExecStartPre виден иначе не тестом, а
// отказом юнита на боевой машине.
func unitCommand(t *testing.T, key string) []string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("..", "..", "build", "package", "systemd", "bsetup-pushd.service"))
	require.NoErrorf(t, err, "юнит поставки обязан лежать в build/package/systemd")

	for _, line := range strings.Split(string(body), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && name == key {
			return strings.Fields(value)
		}
	}
	require.Failf(t, "ключ не найден", "в юните нет %s", key)
	return nil
}

// readRepo — файл репозитория по пути от его корня.
func readRepo(t *testing.T, parts ...string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
	require.NoErrorf(t, err, "файл репозитория %s", filepath.Join(parts...))
	return body
}

// layoutWith раскладывает /etc/bsetup-pushd во временном каталоге: основной
// файл main, пустые conf.d и tenants.d и файлы files (путь от каталога
// основного файла → содержимое); возвращает путь основного файла.
func layoutWith(t *testing.T, main []byte, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"conf.d", "tenants.d"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, sub), 0o750))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), main, 0o640))
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(body), 0o640))
	}
	return filepath.Join(dir, "config.toml")
}

// packagedLayout — раскладка пакета: conffile build/package/config/config.toml
// и файлы files рядом.
func packagedLayout(t *testing.T, files map[string]string) string {
	t.Helper()
	return layoutWith(t, readRepo(t, "build", "package", "config", "config.toml"), files)
}

// ExecStartPre обязан быть настоящей командой CLI: юнит проверяет
// конфигурацию до запуска (FR-49), и опечатка в подкоманде или флаге
// превратила бы предполётную проверку в отказ юнита на ровном месте.
func TestUnitPreflightIsARealSubcommand(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "тестовый-ключ")

	args := unitCommand(t, "ExecStartPre")
	require.Greaterf(t, len(args), 1, "ExecStartPre обязан содержать подкоманду, а не только путь к бинарю")

	// Путь из юнита на машине разработчика не существует, поэтому подменяется
	// раскладкой пакета: conffile и портал default, каким его создаёт postinst.
	args = append([]string{}, args[1:]...)
	args[len(args)-1] = packagedLayout(t, map[string]string{"tenants.d/default.toml": "[[tenant]]\nid = \"default\"\n"})

	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)

	require.Zerof(t, code, "команда юнита %q не отработала: %s", strings.Join(args, " "), errOut.String())
	assert.Containsf(t, out.String(), "конфигурация корректна",
		"ExecStartPre обязан именно проверять конфигурацию, вывод: %q", out.String())
}

// ADR-0006 и ADR-0073: поставленная конфигурация без ключа портала не
// стартует, а называет, чего не хватает. Образ несёт портал default без
// ключа — отказ называет портал, его файл и переменные ключа. Пакет ключ
// создаёт сам, но без единого файла порталов — администратор удалил
// default.toml — отказ называет tenants.d (ADR-0067).
func TestPackagedConfigRefusesUntilSigningKeyIsSet(t *testing.T) {
	isolateEnvironment(t)
	image := layoutWith(t, readRepo(t, "build", "package", "config", "docker.toml"),
		map[string]string{"tenants.d/default.toml": string(readRepo(t, "build", "package", "config", "docker-default.toml"))})
	for name, c := range map[string]struct {
		path string
		want []string
	}{
		"образ без ключа": {image, []string{
			`арендатор "default" (` + filepath.Join(filepath.Dir(image), "tenants.d", "default.toml") + `): key: ключ подписи пуст`,
			"BSPUSH_TENANT_DEFAULT_KEY либо BSPUSH_TENANT_DEFAULT_KEY_FILE",
		}},
		"пакет без файлов порталов": {packagedLayout(t, nil), []string{"не задан ни один арендатор", "tenants.d/*.toml"}},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run([]string{"config", "-config", c.path}, &out, &errOut)

			require.NotZerof(t, code, "конфигурация без ключа портала обязана отвергаться, вывод: %q", out.String())
			for _, want := range c.want {
				assert.Containsf(t, errOut.String(), want, "отказ называет %q, вышло: %q", want, errOut.String())
			}
		})
	}
}
