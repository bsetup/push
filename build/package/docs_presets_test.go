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

// Справочник конфигурации показывает пресеты и образцы целиком и называет
// блок содержимым файла configs/. Цитата — копия, а копия разошлась: у
// standalone и single в документе стоял ключ-плейсхолдер, которого в файле
// нет, — читатель, скопировавший блок, поднимал сервер с общеизвестным
// ключом, а у cluster и single из цитаты выпали комментарии о шине и базах
// Redis. Каждый пресет, кроме конфигурации разработки, и каждый образец
// conf.d и tenants.d цитируется дословно, и совпадение держит этот тест, а не
// внимание читающего.
func TestConfigurationDocumentQuotesEveryPresetVerbatim(t *testing.T) {
	blocks := fencedBlocks(readDoc(t, "configuration.md"))
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	var names []string
	for _, path := range presets {
		if filepath.Base(path) != devPreset { // ключ в ней общеизвестен, в поставку она не входит
			names = append(names, filepath.Base(path))
		}
	}
	names = append(names, samples(t)...)

	for _, name := range names {
		body := readSample(t, name)
		var quoted bool
		for _, block := range blocks {
			if block+"\n" == body {
				quoted = true
			}
		}
		assert.Truef(t, quoted, "docs/configuration.md обязан цитировать configs/%s дословно, от первой строки до последней",
			name)
	}
	assert.GreaterOrEqualf(t, len(names), 5,
		"найдено %d — пресеты standalone, single, cluster и образцы bitrix-env и example", len(names))
}
