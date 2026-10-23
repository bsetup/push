package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitEnvironment и unitUser — то, что делает проверку конфигурации проверкой
// той, с которой стартует юнит: его EnvironmentFile и его пользователь (права
// на conffile 0640 root:bsetup-pushd и на пару TLS — те же, что у ExecStartPre).
const (
	unitEnvironment = "EnvironmentFile=/etc/default/bsetup-pushd"
	unitUser        = "User=bsetup-pushd"
)

// Проверка конфигурации на машине с пакетом идёт с окружением и пользователем
// юнита: ключ подписи и WS_HOST документы советуют держать в
// /etc/default/bsetup-pushd, а голый «bsetup-pushd config» в оболочке
// администратора их не видит — отказывает «не задан ключ» и печатает
// слушателей на 127.0.0.1 (стенд приёмки шага 27). Каждое предложение
// запустить config — в документе развёртывания, тексте postinst и комментарии
// conffile — обязано нести окружение и пользователя юнита в той же строке или
// строкой выше. Исключения узкие и названы: ExecStartPre юнита получает
// окружение от systemd сам, а в разделе «Docker» окружение задаёт docker run
// или compose — /etc/default там нет вовсе.
func TestConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	sources := map[string]string{
		"docs/deployment.md":          filepath.Join("..", "..", "docs", "deployment.md"),
		"build/package/deb/postinst":  filepath.Join("deb", "postinst"),
		"build/package/config/config": conffileSource,
	}
	for name, path := range sources {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "%s", name)
		found := checkConfigInstructions(t, name, string(body))
		assert.Positivef(t, found, "%s обязан предлагать проверку конфигурации без запуска", name)
	}
}

// Финальная проверка (рецензия шага 27): пресеты уезжают в пакет как
// /usr/share/bsetup-pushd/examples/ и копируются на место conffile целиком —
// вместе с комментарием, который советовал голый «bsetup-pushd config».
// Проверяются и пресеты репозитория, и то, что из них легло в дерево пакета.
func TestPresetConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	var checked int
	for _, path := range presets {
		if filepath.Base(path) == "dev.toml" {
			continue // конфигурация разработки в поставку не входит
		}
		body, readErr := os.ReadFile(path)
		require.NoErrorf(t, readErr, "пресет %s", path)
		checkConfigInstructions(t, "configs/"+filepath.Base(path), string(body))
		checked++
	}
	assert.GreaterOrEqualf(t, checked, 4, "пресетов найдено %d", checked)

	dest := stage(t, "bookworm", "amd64")
	examples, err := filepath.Glob(filepath.Join(dest, "usr", "share", "bsetup-pushd", "examples", "*.toml"))
	require.NoError(t, err)
	require.NotEmptyf(t, examples, "в дереве пакета нет пресетов examples/")
	for _, path := range examples {
		body, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		checkConfigInstructions(t, "examples/"+filepath.Base(path), string(body))
	}
}

// checkConfigInstructions — каждое «pushd config» текста несёт окружение и
// пользователя юнита в той же строке или строкой выше; возвращает, сколько
// таких предложений нашлось.
func checkConfigInstructions(t *testing.T, name, body string) int {
	t.Helper()
	lines := strings.Split(body, "\n")
	found := 0
	docker := false
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			docker = strings.HasPrefix(line, "## 3. Docker")
		}
		if !strings.Contains(line, "pushd config") || strings.Contains(line, "ExecStartPre=") || docker {
			continue
		}
		found++
		context := line
		if i > 0 {
			context = lines[i-1] + "\n" + line
		}
		for _, want := range []string{unitEnvironment, unitUser} {
			assert.Containsf(t, context, want,
				"%s:%d предлагает проверить конфигурацию не так, как её проверит юнит (нет %s):\n%s", name, i+1, want, context)
		}
	}
	return found
}
