package main

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const requirements = `# Требования

- **FR-01** Первое.
- **FR-02** Второе.
- **NFR-01** Третье.
`

// registry — реестр с таблицей трассируемости из перечисленных строк и чужой
// таблицей следом: строки вне раздела не читаются.
func registry(rows ...string) *fstest.MapFile {
	text := "# Реестр\n\n## Трассируемость требований\n\n| Требование | Тесты | Иначе |\n|---|---|---|\n"
	for _, r := range rows {
		text += r + "\n"
	}
	text += "\n## Следующий раздел\n\n| FR-99 | `TestElsewhere` | — |\n"
	return &fstest.MapFile{Data: []byte(text)}
}

func tree(reg *fstest.MapFile) fstest.MapFS {
	return fstest.MapFS{
		requirementsPath: {Data: []byte(requirements)},
		registryPath:     reg,
	}
}

var listed = map[string]bool{"TestFirst": true, "FuzzSecond": true}

// Полная таблица с существующими тестами и проверкой иначе чем тестом —
// без замечаний.
func TestCompleteTableHasNoProblems(t *testing.T) {
	fsys := tree(registry(
		"| FR-01 | `TestFirst`, `FuzzSecond` | — |",
		"| FR-02 | `TestFirst` (случай «второй») | `make audit` |",
		"| NFR-01 | — | ревью: каждый коммит |",
	))

	problems, err := check(fsys, listed)

	require.NoErrorf(t, err, "реестр и требования читаются")
	assert.Emptyf(t, problems, "полная таблица не даёт замечаний")
}

// Каждое расхождение названо: требование без строки, строка без требования,
// повтор, строка без проверки, тест, которого нет в go test -list.
func TestEveryDivergenceIsNamed(t *testing.T) {
	fsys := tree(registry(
		"| FR-01 | `TestFirst` | — |",
		"| FR-01 | `TestFirst` | — |",
		"| FR-03 | `TestFirst` | — |",
		"| NFR-01 | — | — |",
		"| FR-02 | `TestGone` | — |",
	))

	problems, err := check(fsys, listed)

	require.NoErrorf(t, err, "реестр и требования читаются")
	assert.Equalf(t, []string{
		"FR-01: строка повторяется",
		"FR-03: такого требования нет в docs/requirements.md",
		"NFR-01: не названо ни теста, ни иной проверки",
		"FR-02: теста TestGone нет в go test -list",
	}, problems, "замечания — в порядке строк таблицы")
}

// Требование без строки — замечание, даже если таблица сама по себе цела.
func TestMissingRequirementIsReported(t *testing.T) {
	problems, err := check(tree(registry("| FR-01 | `TestFirst` | — |")), listed)

	require.NoErrorf(t, err, "реестр и требования читаются")
	assert.Equalf(t, []string{"FR-02: требования нет в таблице", "NFR-01: требования нет в таблице"}, problems,
		"каждое требование без строки названо")
}

// Без раздела таблицы сверять нечего — отказ, а не тишина.
func TestMissingSectionIsAnError(t *testing.T) {
	fsys := fstest.MapFS{
		requirementsPath: {Data: []byte(requirements)},
		registryPath:     {Data: []byte("# Реестр\n")},
	}

	_, err := check(fsys, listed)

	require.Errorf(t, err, "реестр без раздела трассируемости — отказ")
	assert.Containsf(t, err.Error(), "Трассируемость требований", "отказ называет раздел: %v", err)
}

// Из вывода go test -list берутся только имена тестов, а не строки итогов.
func TestParseListKeepsOnlyTestNames(t *testing.T) {
	out := "TestFirst\nFuzzSecond\nExampleThird\nok  \tbsetup-push/a\t0.1s\n?   \tbsetup-push/b\t[no test files]\n"

	assert.Equalf(t, map[string]bool{"TestFirst": true, "FuzzSecond": true, "ExampleThird": true},
		parseList([]byte(out)), "строки итогов пакетов — не имена тестов")
}
