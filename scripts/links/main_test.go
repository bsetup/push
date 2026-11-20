package main

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func md(text string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(text)} }

// target — документ, на который ссылаются фикстуры: кириллица, `код` и номер
// раздела в заголовке, повтор заголовка.
const target = "# Развёртывание\n\n## 5. Интеграция с `nginx`\n\n### Пример\n\n### Пример\n"

func TestWorkingLinksPass(t *testing.T) {
	fsys := fstest.MapFS{
		"docs/deployment.md": md(target),
		"docs/adr/0001-x.md": md("# ADR\n"),
		"configs/a.toml":     md("x = 1\n"),
		"README.md": md("[развёртывание](docs/deployment.md), [§5](docs/deployment.md#5-интеграция-с-nginx),\n" +
			"[второй пример](docs/deployment.md#пример-1), [ADR](docs/adr/), [пресет](configs/a.toml),\n" +
			"[Go](https://go.dev/ref/spec) и <https://github.com/bsetup/push>\n\n[ref]: docs/adr/0001-x.md\n"),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "проверка обязана проходить")
	assert.Emptyf(t, problems, "все ссылки ведут на существующее")
}

func TestBrokenLinksAreReported(t *testing.T) {
	for _, tt := range []struct{ name, link, want string }{
		{"нет файла", "[x](docs/missing.md)", "файла или каталога нет"},
		{"нет якоря", "[x](docs/deployment.md#6-интеграция)", "нет заголовка с якорем «6-интеграция»"},
		{"якорь своего документа", "[x](#нет-такого)", "нет заголовка с якорем «нет-такого»"},
		{"за пределами репозитория", "[x](../outside.md)", "ведёт за пределы репозитория"},
		{"домен вне списка", "[x](https://example.org/page)", "домен example.org не в списке"},
		{"не http", "[x](ftp://go.dev/x)", "схема ftp"},
		{"ссылка-определение", "[x]: docs/gone.md", "файла или каталога нет"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{"docs/deployment.md": md(target), "README.md": md("# R\n\n" + tt.link + "\n")}

			problems, err := check(fsys)

			require.NoErrorf(t, err, "проверка обязана проходить")
			require.Lenf(t, problems, 1, "одна битая ссылка: %v", problems)
			assert.Containsf(t, problems[0], tt.want, "причина отказа: %q", problems[0])
			assert.Truef(t, strings.HasPrefix(problems[0], "README.md:3: "), "отказ называет файл и строку: %q", problems[0])
		})
	}
}

// Пример в блоке кода и `ссылка` в строке кода проверку не задевают, даже
// когда указывают на несуществующий файл.
func TestLinksInCodeAreIgnored(t *testing.T) {
	fsys := fstest.MapFS{
		"README.md": md(
			"# R\n\n```markdown\n[x](missing.md)\n```\n\n  ```bash\n  [y](gone.md)\n  ```\n\nстрока `[z](nowhere.md)` с кодом\n",
		),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "проверка обязана проходить")
	assert.Emptyf(t, problems, "ссылок вне кода нет")
}

// Markdown в служебных каталогах и артефактах сборки не проверяется.
func TestToolDirectoriesAreSkipped(t *testing.T) {
	fsys := fstest.MapFS{
		".superpowers/sdd/plan.md": md("[x](missing.md)\n"),
		"dist/notes.md":            md("[x](missing.md)\n"),
		"README.md":                md("# R\n"),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "проверка обязана проходить")
	assert.Emptyf(t, problems, "служебные каталоги не проверяются")
}
