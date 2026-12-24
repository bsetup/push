package packaging

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fencedBlocks — содержимое всех блоков кода документа.
func fencedBlocks(doc string) []string {
	var blocks []string
	var current []string
	inside := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "```") {
			if inside {
				blocks = append(blocks, strings.Join(current, "\n"))
				current = nil
			}
			inside = !inside
			continue
		}
		if inside {
			current = append(current, line)
		}
	}
	return blocks
}

// Каждый путь из таблицы состава пакета обязан существовать в собираемом дереве.
func TestDeploymentDocumentListsEveryPackagedPath(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	const name = "deployment/debian.md"
	_, section, found := strings.Cut(readPublicDoc(t, name), "\n## Состав пакета\n")
	require.Truef(t, found, "в %s нет раздела «Состав пакета»", name)
	section, _, _ = strings.Cut(section, "\n## ")

	var checked int
	for _, row := range strings.Split(section, "\n") {
		if !strings.HasPrefix(row, "| ") {
			continue
		}
		for _, cell := range strings.Split(row, "|") {
			path := strings.Trim(strings.TrimSpace(cell), "`")
			if !strings.HasPrefix(path, "/") {
				continue
			}
			checked++
			// Строки с пресетами и образцами описывают каталог целиком: имена
			// файлов в них заменены шаблоном, и сверяется существование
			// каталога.
			if strings.Contains(path, "*") {
				assert.DirExistsf(t, inTree(t, dest, filepath.Dir(path)),
					"%s обещает пресеты в %s", name, path)
				continue
			}
			assert.FileExistsf(t, inTree(t, dest, path), "%s обещает файл %s, но пакет его не несёт", name, path)
		}
	}
	assert.GreaterOrEqualf(t, checked, 6, "в таблице %s найдено всего %d путей", name, checked)
}

// NFR-21: требование закрыть маршрут публикации от внешней сети зафиксировано
// в документации, а не подразумевается. Проверять его кодом нечем: маршрут
// закрывает топология, а не сервер, поэтому проверяется наличие требования в
// тексте.
func TestDeploymentDocumentRequiresPubClosedFromExternalNetwork(t *testing.T) {
	const name = "deployment/nginx.md"
	doc := readPublicDoc(t, name)

	var stated bool
	for _, line := range strings.Split(doc, "\n") {
		if strings.Contains(line, "pub/") && strings.Contains(line, "закрыт") && strings.Contains(line, "внешней сети") {
			stated = true
		}
	}

	assert.Truef(t, stated,
		"в %s нет явного требования закрыть маршрут публикации от внешней сети (NFR-21)", name)
}
