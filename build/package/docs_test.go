package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deploymentDoc(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", "deployment.md"))
	require.NoErrorf(t, err, "документация развёртывания обязана лежать в docs/deployment.md")
	return string(body)
}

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

// Документация цитирует юнит, logrotate, Dockerfile, conffile и портал
// default образа целиком. Цитата — копия, а копия расходится с оригиналом при
// первой же правке, поэтому совпадение проверяется тестом, а не вниманием
// читающего.
func TestDeploymentDocumentQuotesShippedFilesVerbatim(t *testing.T) {
	blocks := fencedBlocks(deploymentDoc(t))

	for _, path := range []string{
		unitFilePath,
		"logrotate/bsetup-pushd",
		dockerfilePath,
		conffileSource,
		imageTenantSource,
	} {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "поставляемый файл %s", path)

		var quoted bool
		for _, block := range blocks {
			if strings.TrimSpace(block) == strings.TrimSpace(string(body)) {
				quoted = true
			}
		}
		assert.Truef(t, quoted, "docs/deployment.md обязан цитировать %s дословно", path)
	}
}

// Таблица состава пакета в §4 — обещание пользователю. Каждый путь из неё
// обязан существовать в собираемом дереве.
func TestDeploymentDocumentListsEveryPackagedPath(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	doc := deploymentDoc(t)
	from := strings.Index(doc, "## 4. Пакеты DEB")
	require.Positivef(t, from, "в docs/deployment.md нет раздела «## 4. Пакеты DEB»")
	section := doc[from:]
	if next := strings.Index(section[1:], "\n## "); next > 0 {
		section = section[:next]
	}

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
					"таблица §4 обещает пресеты в %s", path)
				continue
			}
			assert.FileExistsf(t, inTree(t, dest, path), "таблица §4 обещает файл %s, но пакет его не несёт", path)
		}
	}
	assert.GreaterOrEqualf(t, checked, 6, "в таблице §4 найдено всего %d путей — разбор таблицы сломался", checked)
}

// NFR-21: требование закрыть маршрут публикации от внешней сети зафиксировано
// в документации, а не подразумевается. Проверять его кодом нечем: маршрут
// закрывает топология, а не сервер, поэтому проверяется наличие требования в
// тексте.
func TestDeploymentDocumentRequiresPubClosedFromExternalNetwork(t *testing.T) {
	doc := deploymentDoc(t)

	var stated bool
	for _, line := range strings.Split(doc, "\n") {
		if strings.Contains(line, "pub/") && strings.Contains(line, "закрыт") && strings.Contains(line, "внешней сети") {
			stated = true
		}
	}

	assert.Truef(t, stated,
		"в docs/deployment.md нет явного требования закрыть маршрут публикации от внешней сети (NFR-21)")
}
