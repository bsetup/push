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

// ExecStartPre обязан быть настоящей командой CLI: юнит проверяет
// конфигурацию до запуска (FR-49), и опечатка в подкоманде или флаге
// превратила бы предполётную проверку в отказ юнита на ровном месте.
func TestUnitPreflightIsARealSubcommand(t *testing.T) {
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "тестовый-ключ")

	args := unitCommand(t, "ExecStartPre")
	require.Greaterf(t, len(args), 1, "ExecStartPre обязан содержать подкоманду, а не только путь к бинарю")

	// Путь из юнита на машине разработчика не существует, поэтому подменяется
	// на источник файла, который туда ставит пакет, — минимальный conffile.
	args = append([]string{}, args[1:]...)
	args[len(args)-1] = filepath.Join("..", "..", "build", "package", "config", "config.toml")

	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)

	require.Zerof(t, code, "команда юнита %q не отработала: %s", strings.Join(args, " "), errOut.String())
	assert.Containsf(t, out.String(), "конфигурация корректна",
		"ExecStartPre обязан именно проверять конфигурацию, вывод: %q", out.String())
}

// ADR-0006 и ADR-0031: пакет ставит конфиг с арендатором default без ключа и
// намеренно не запускает сервис. Обещание postinst — «сервер не стартует без
// ключа» — обязано быть правдой, иначе инструкция вводит в заблуждение. Отказ
// называет арендатора и переменную, которой ключ задают.
func TestPackagedConfigRefusesUntilSigningKeyIsSet(t *testing.T) {
	isolateEnvironment(t)
	shipped := filepath.Join("..", "..", "build", "package", "config", "config.toml")

	var out, errOut bytes.Buffer
	code := run([]string{"config", "-config", shipped}, &out, &errOut)

	require.NotZerof(t, code, "конфиг пакета без ключа обязан отвергаться, вывод: %q", out.String())
	assert.Containsf(t, errOut.String(), `арендатор "default": key: ключ подписи пуст`,
		"отказ обязан назвать ключ подписи причиной, вышло: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "BSPUSH_TENANT_DEFAULT_KEY",
		"отказ обязан назвать переменную ключа, вышло: %q", errOut.String())
}
