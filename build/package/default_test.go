package packaging

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Шаблон /etc/default/bsetup-pushd заготавливает адреса слушателей пресета
// bitrix-env — WS_HOST оригинала (П2-02). Переменная адресует слушатель по
// индексу, поэтому заготовка обязана совпадать с порядком и портами пресета:
// разъехавшись, она переназначила бы sub-порт на pub и наоборот. Строки
// закомментированы — conffile ставится и там, где пресет не используется.
func TestDefaultEnvironmentPreparesBitrixEnvListenerAddresses(t *testing.T) {
	preset, err := os.ReadFile(filepath.Join("..", "..", "configs", "bitrix-env.toml"))
	require.NoErrorf(t, err, "пресет bitrix-env")
	template, err := os.ReadFile(filepath.Join("default", "bsetup-pushd"))
	require.NoErrorf(t, err, "шаблон /etc/default")

	listener := regexp.MustCompile(`(?m)^\[\[listener\]\]\naddress = "127\.0\.0\.1:(\d+)"$`)
	ports := listener.FindAllStringSubmatch(string(preset), -1)
	require.Lenf(t, ports, 8, "пресет bitrix-env — восемь слушателей на 127.0.0.1")
	for i, p := range ports {
		line := fmt.Sprintf("#BSPUSH_LISTENER_%d_ADDRESS=WS_HOST:%s\n", i, p[1])
		assert.Containsf(t, string(template), line, "шаблон обязан заготовить адрес listener[%d] пресета", i)
	}
	for _, line := range strings.Split(string(template), "\n") {
		assert.Falsef(t, strings.HasPrefix(line, "BSPUSH_LISTENER_"),
			"адрес слушателя в шаблоне не действует, пока его не раскомментировали: %q", line)
	}
}
