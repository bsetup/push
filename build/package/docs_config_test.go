package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitEnvironment — то, что делает проверку конфигурации проверкой той, с
// которой стартует юнит: его EnvironmentFile.
const unitEnvironment = "EnvironmentFile=/etc/default/bsetup-pushd"

// Проверка конфигурации на машине с пакетом идёт с окружением юнита: ключ
// подписи и WS_HOST документы советуют держать в /etc/default/bsetup-pushd,
// а голый «bsetup-pushd config» в оболочке администратора их не видит —
// отказывает «не задан ключ» и печатает слушателей на 127.0.0.1 (стенд
// приёмки шага 27). Каждое предложение запустить config на установленном
// пакете — в документах, тексте postinst и комментарии conffile — обязано
// нести окружение юнита в той же строке или строкой выше; ExecStartPre юнита
// получает его от systemd сам.
func TestConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	sources := map[string]string{
		"docs/deployment.md":          filepath.Join("..", "..", "docs", "deployment.md"),
		"build/package/deb/postinst":  filepath.Join("deb", "postinst"),
		"build/package/config/config": conffileSource,
	}
	for name, path := range sources {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "%s", name)
		lines := strings.Split(string(body), "\n")
		found := 0
		for i, line := range lines {
			if !strings.Contains(line, "config -config /etc/bsetup-pushd/config.toml") || strings.Contains(line, "ExecStartPre=") {
				continue
			}
			found++
			context := line
			if i > 0 {
				context = lines[i-1] + "\n" + line
			}
			assert.Containsf(t, context, unitEnvironment,
				"%s:%d предлагает проверить конфигурацию без окружения юнита — ключ из /etc/default не виден:\n%s", name, i+1, context)
		}
		assert.Positivef(t, found, "%s обязан предлагать проверку конфигурации без запуска", name)
	}
}
