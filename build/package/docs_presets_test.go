package packaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readDoc — документ из docs/ целиком.
func readDoc(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
	require.NoErrorf(t, err, "документ docs/%s обязан существовать", name)
	return string(body)
}

// Справочник конфигурации показывает пресеты целиком и называет блок
// содержимым файла configs/. Цитата — копия, а копия разошлась: у standalone и
// single в документе стоял ключ-плейсхолдер, которого в файле нет, — читатель,
// скопировавший блок, поднимал сервер с общеизвестным ключом (аудит П8-12), а
// у cluster и single из цитаты выпали комментарии о шине и базах Redis. Каждый
// пресет, кроме конфигурации разработки, цитируется дословно, и совпадение
// держит этот тест, а не внимание читающего.
func TestConfigurationDocumentQuotesEveryPresetVerbatim(t *testing.T) {
	blocks := fencedBlocks(readDoc(t, "configuration.md"))
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)

	var checked int
	for _, path := range presets {
		if filepath.Base(path) == "dev.toml" {
			continue // ключ в ней общеизвестен, в поставку она не входит
		}
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "пресет %s", path)

		var quoted bool
		for _, block := range blocks {
			if block+"\n" == string(body) {
				quoted = true
			}
		}
		checked++
		assert.Truef(t, quoted, "docs/configuration.md обязан цитировать configs/%s дословно, от первой строки до последней",
			filepath.Base(path))
	}
	assert.GreaterOrEqualf(t, checked, 4, "пресетов найдено %d — standalone, single, cluster и bitrix-env", checked)
}
