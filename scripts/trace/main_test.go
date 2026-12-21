package main

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	functionalSource    = "docs/requirements/functional.md"
	nonfunctionalSource = "docs/requirements/nonfunctional.md"
)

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
		functionalSource: {Data: []byte("# Функциональные требования\n\n" +
			"См. **FR-99** и **NFR-99**.\n\n- **FR-01** Первое.\n- **FR-02** Второе.\n")},
		nonfunctionalSource: {Data: []byte("# Нефункциональные требования\n\n- **NFR-01** Третье.\n")},
		tracePath:           doc,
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
		"FR-03: такого требования нет в docs/requirements/",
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

func TestMissingRequirementSourceIsAnError(t *testing.T) {
	fsys := tree(traceDoc())
	delete(fsys, nonfunctionalSource)
	fsys["docs/requirements.md"] = &fstest.MapFile{Data: []byte("- **NFR-01** Старый указатель.\n")}

	_, err := readRequirements(fsys)

	require.Errorf(t, err, "отсутствие главы нельзя восполнить старым указателем")
	assert.ErrorContainsf(t, err, "docs/requirements/nonfunctional.md", "отказ называет отсутствующую главу")
}

func TestDuplicateRequirementDefinitionIsAnError(t *testing.T) {
	fsys := tree(traceDoc())
	fsys[functionalSource] = &fstest.MapFile{Data: []byte("- **FR-01** Первое.\n- **FR-01** Дубль.\n")}

	_, err := readRequirements(fsys)

	require.ErrorContainsf(t, err, "docs/requirements/functional.md", "отказ называет главу с дублем")
	require.ErrorContainsf(t, err, "FR-01", "отказ называет повторное определение")
}

func TestWrongRequirementPrefixIsAnError(t *testing.T) {
	fsys := tree(traceDoc())
	fsys[functionalSource] = &fstest.MapFile{Data: []byte("- **FR-01** Первое.\n- **NFR-02** Чужое.\n")}

	_, err := readRequirements(fsys)

	require.ErrorContainsf(t, err, "docs/requirements/functional.md", "отказ называет главу с чужим префиксом")
	require.ErrorContainsf(t, err, "NFR-02", "отказ называет ошибочно помещённое требование")
}

func TestMissingRequirementDefinitionsIsAnError(t *testing.T) {
	fsys := tree(traceDoc())
	fsys[nonfunctionalSource] = &fstest.MapFile{Data: []byte("См. **NFR-01** в другом документе.\n")}

	_, err := readRequirements(fsys)

	require.Errorf(t, err, "упоминание в прозе не считается определением")
	assert.ErrorContainsf(t, err, "docs/requirements/nonfunctional.md", "отказ называет главу без определений")
}

func TestRequirementDefinitionsIgnoreFencedExamples(t *testing.T) {
	tests := []struct {
		name    string
		example string
	}{
		{
			name:    "тильды с языком и хвостовым пробелом",
			example: "~~~markdown\n- **FR-99** Пример.\n~~~ \t\n",
		},
		{
			name: "отступ до трёх пробелов и более длинное закрытие обратных кавычек",
			example: "   ````markdown\n- **FR-99** Пример.\n```\n~~~~\n    ````\n" +
				"- **NFR-02** После строки с четырьмя пробелами.\n````markdown\n" +
				"- **NFR-03** После метки с текстом.\n  `````\n",
		},
		{
			name:    "четыре пробела не открывают ограду",
			example: "    ```markdown\n    - **FR-99** Пример.\n\n",
		},
		{
			name:    "табуляция не открывает ограду",
			example: "\t~~~markdown\n\t- **FR-99** Пример.\n\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := tree(traceDoc())
			fsys[functionalSource] = &fstest.MapFile{Data: []byte(tt.example + "- **FR-01** Первое.\n")}

			ids, err := readRequirements(fsys)

			require.NoErrorf(t, err, "пример не скрывает и не подменяет определение")
			assert.Equalf(t, []string{"FR-01", "NFR-01"}, ids, "читаются только определения вне примера")
		})
	}
}

func TestFencedExampleDoesNotSupplyRequirementDefinitions(t *testing.T) {
	fsys := tree(traceDoc())
	fsys[nonfunctionalSource] = &fstest.MapFile{Data: []byte("```\n- **NFR-01** Только пример.\n```\n")}

	_, err := readRequirements(fsys)

	require.Errorf(t, err, "глава без определений вне примера не проходит проверку")
	assert.ErrorContainsf(t, err, "docs/requirements/nonfunctional.md", "отказ называет главу без определений")
}

// Документ без раздела таблицы даёт ошибку, которая называет раздел и документ,
// даже если строки требований стоят под другим заголовком.
func TestMissingSectionIsAnError(t *testing.T) {
	fsys := tree(&fstest.MapFile{Data: []byte("# Трассируемость требований\n\n## Другой раздел\n\n" +
		"| FR-01 | `internal/a.TestFirst` | — |\n")})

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
