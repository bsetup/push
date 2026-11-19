package main

import (
	"strings"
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

// traceDoc — документ трассируемости с таблицей из перечисленных строк и
// чужой таблицей следом: строки вне раздела не читаются.
func traceDoc(rows ...string) *fstest.MapFile {
	var text strings.Builder
	text.WriteString("# Трассируемость требований\n\n" + sectionTitle + "\n\n")
	text.WriteString("| Требование | Тесты | Иначе |\n|---|---|---|\n")
	for _, r := range rows {
		text.WriteString(r + "\n")
	}
	text.WriteString("\n## Следующий раздел\n\n| FR-99 | `TestElsewhere` | — |\n")
	return &fstest.MapFile{Data: []byte(text.String())}
}

func tree(doc *fstest.MapFile) fstest.MapFS {
	return fstest.MapFS{
		requirementsPath: {Data: []byte(requirements)},
		tracePath:        doc,
	}
}

var listed = map[string]map[string]bool{
	"internal/a": {"TestFirst": true, "FuzzSecond": true},
	"internal/b": {"TestOther": true},
}

// Полная таблица с существующими тестами и проверкой иначе чем тестом —
// без замечаний.
func TestCompleteTableHasNoProblems(t *testing.T) {
	fsys := tree(traceDoc(
		"| FR-01 | `internal/a.TestFirst`, `internal/a.FuzzSecond` | — |",
		"| FR-02 | `internal/a.TestFirst` (случай «второй») | `make audit` |",
		"| NFR-01 | — | ревью: каждый коммит |",
	))

	problems, err := check(fsys, listed)

	require.NoErrorf(t, err, "документ трассируемости и требования читаются")
	assert.Emptyf(t, problems, "полная таблица не даёт замечаний")
}

// Каждое расхождение названо: требование без строки, строка без требования,
// повтор, строка без проверки, тест, которого нет в go test -list своего
// пакета, тест без пакета.
func TestEveryDivergenceIsNamed(t *testing.T) {
	fsys := tree(traceDoc(
		"| FR-01 | `internal/a.TestFirst` | — |",
		"| FR-01 | `internal/a.TestFirst` | — |",
		"| FR-03 | `internal/a.TestFirst` | — |",
		"| NFR-01 | — | — |",
		"| FR-02 | `internal/a.TestGone`, `TestFirst` | — |",
	))

	problems, err := check(fsys, listed)

	require.NoErrorf(t, err, "документ трассируемости и требования читаются")
	assert.Equalf(t, []string{
		"FR-01: строка повторяется",
		"FR-03: такого требования нет в docs/requirements.md",
		"NFR-01: не названо ни теста, ни иной проверки",
		"FR-02: тест TestFirst назван без пакета — «путь.TestFirst»",
		"FR-02: теста TestGone нет в go test -list пакета internal/a",
	}, problems, "замечания — в порядке строк таблицы")
}

// Одноимённый тест другого пакета не выдаёт себя за удалённый: тест ищется в
// пакете, который назван в таблице.
func TestSameNameInAnotherPackageDoesNotMask(t *testing.T) {
	fsys := tree(traceDoc(
		"| FR-01 | `internal/a.TestOther` | — |",
		"| FR-02 | `internal/a.TestFirst` | — |",
		"| NFR-01 | `internal/b.TestOther` | — |",
	))

	problems, err := check(fsys, listed)

	require.NoErrorf(t, err, "документ трассируемости и требования читаются")
	assert.Equalf(t, []string{"FR-01: теста TestOther нет в go test -list пакета internal/a"}, problems,
		"TestOther есть только в internal/b, и строка FR-01 обязана об этом сказать")
}

// Требование без строки — замечание, даже если таблица сама по себе цела.
func TestMissingRequirementIsReported(t *testing.T) {
	problems, err := check(tree(traceDoc("| FR-01 | `internal/a.TestFirst` | — |")), listed)

	require.NoErrorf(t, err, "документ трассируемости и требования читаются")
	assert.Equalf(t, []string{"FR-02: требования нет в таблице", "NFR-01: требования нет в таблице"}, problems,
		"каждое требование без строки названо")
}

// Документ без раздела таблицы даёт ошибку, которая называет раздел и документ,
// даже если строки требований стоят под другим заголовком.
func TestMissingSectionIsAnError(t *testing.T) {
	fsys := fstest.MapFS{
		requirementsPath: {Data: []byte(requirements)},
		tracePath: {Data: []byte("# Трассируемость требований\n\n## Другой раздел\n\n" +
			"| FR-01 | `internal/a.TestFirst` | — |\n")},
	}

	_, err := check(fsys, listed)

	require.Errorf(t, err, "документ без раздела таблицы — отказ")
	assert.Containsf(t, err.Error(), "Требования и проверки", "отказ называет раздел: %v", err)
	assert.Containsf(t, err.Error(), tracePath, "отказ называет документ: %v", err)
}

// Вывод go test -list раскладывается по пакетам: имена — пакету, чья строка
// итога идёт следом; сами строки итогов в имена не попадают.
func TestParseListGroupsNamesByPackage(t *testing.T) {
	out := "TestFirst\nFuzzSecond\nok  \tbsetup-push/internal/a\t0.1s\n?   \tbsetup-push/internal/c\t[no test files]\n" +
		"ExampleThird\nTestFirst\nok  \tbsetup-push/cmd/b\t0.2s\n"

	assert.Equalf(t, map[string]map[string]bool{
		"internal/a": {"TestFirst": true, "FuzzSecond": true},
		"internal/c": {},
		"cmd/b":      {"ExampleThird": true, "TestFirst": true},
	}, parseList([]byte(out)), "имена разложены по пакетам своих строк итога")
}
