package main

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const registry = registryPath

// doc — реестр с таблицей пропусков из перечисленных строк.
func doc(rows ...string) *fstest.MapFile {
	var text strings.Builder
	text.WriteString("# Реестр\n\n## Тесты, ждущие своего шага\n\n| Тест | Файл | Пропуск |\n|---|---|---|\n")
	for _, r := range rows {
		text.WriteString(r + "\n")
	}
	text.WriteString("\n## Следующий раздел\n\n| `TestElsewhere` | `x_test.go` | шаг 99: П0-00 |\n")
	return &fstest.MapFile{Data: []byte(text.String())}
}

// goFile — тестовый файл фикстуры. Вызовы пропуска в исходнике фикстур
// записаны как «t.@Skip»: иначе сверка всего репозитория нашла бы их в этом
// самом файле и приняла бы за настоящие.
func goFile(src string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(strings.ReplaceAll(src, "t.@Skip", "t.Skip"))}
}

const skipped = `package a

func TestWaits(t *testing.T) {
	t.@Skip("шаг 20: П4-01")
}

func FuzzWaits(f *testing.F) {
	f.Fuzz(func(t *testing.T, s string) {
		if s == "" {
			t.@Skip("шаг 24: П11-13")
		}
		if s == "x" {
			t.@Skip("шаг 24: П11-13")
		}
	})
}
`

func TestMatchingRegistryPasses(t *testing.T) {
	fsys := fstest.MapFS{
		registry: doc(
			"| `TestWaits` | `internal/a/a_test.go` | шаг 20: П4-01 |",
			"| `FuzzWaits` | `internal/a/a_test.go` | шаг 24: П11-13 |",
		),
		"internal/a/a_test.go": goFile(skipped),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	assert.Emptyf(t, problems, "реестр совпадает с кодом — расхождений нет")
}

// Пропуск в коде без строки в реестре — расхождение: шаг, снявший пропуск,
// обязан обновить реестр, и наоборот.
func TestSkipMissingFromRegistryIsReported(t *testing.T) {
	fsys := fstest.MapFS{
		registry:               doc("| `TestWaits` | `internal/a/a_test.go` | шаг 20: П4-01 |"),
		"internal/a/a_test.go": goFile(skipped),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	require.Lenf(t, problems, 1, "один пропуск без строки в реестре: %v", problems)
	assert.Containsf(t, problems[0], "FuzzWaits", "отчёт обязан называть тест: %q", problems[0])
	assert.Containsf(t, problems[0], "нет в реестре", "отчёт обязан называть сторону расхождения: %q", problems[0])
}

func TestRegistryRowWithoutSkipIsReported(t *testing.T) {
	fsys := fstest.MapFS{
		registry: doc(
			"| `TestWaits` | `internal/a/a_test.go` | шаг 20: П4-01 |",
			"| `FuzzWaits` | `internal/a/a_test.go` | шаг 24: П11-13 |",
			"| `TestGone` | `internal/a/a_test.go` | шаг 19: П4-03 |",
		),
		"internal/a/a_test.go": goFile(skipped),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	require.Lenf(t, problems, 1, "одна строка реестра без пропуска в коде: %v", problems)
	assert.Containsf(t, problems[0], "TestGone", "отчёт обязан называть тест: %q", problems[0])
	assert.Containsf(t, problems[0], "нет в коде", "отчёт обязан называть сторону расхождения: %q", problems[0])
}

// Пропуск, привязанный не к тому шагу или находке, — тоже расхождение: строка
// реестра описывает именно этот пропуск, а не «какой-нибудь в этом тесте».
func TestWrongStepIsReported(t *testing.T) {
	fsys := fstest.MapFS{
		registry: doc(
			"| `TestWaits` | `internal/a/a_test.go` | шаг 21: П4-01 |",
			"| `FuzzWaits` | `internal/a/a_test.go` | шаг 24: П11-13 |",
		),
		"internal/a/a_test.go": goFile(skipped),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	assert.Lenf(t, problems, 2, "чужой шаг — пропуск без строки и строка без пропуска: %v", problems)
}

// Пропуск с номером шага, но не по формату «шаг N: ID», не сверить ни с чем:
// это ошибка, а не молчаливо проигнорированная строка.
func TestMalformedStepSkipIsReported(t *testing.T) {
	src := "package a\n\nfunc TestOdd(t *testing.T) {\n\tt.@Skip(\"шаг 20 — потом\")\n}\n"
	fsys := fstest.MapFS{
		registry:               doc(),
		"internal/a/a_test.go": goFile(src),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	require.Lenf(t, problems, 1, "пропуск не по формату обязан попасть в отчёт: %v", problems)
	assert.Containsf(t, problems[0], "формат", "отчёт обязан называть причину: %q", problems[0])
}

// Пропуски по другим причинам — нет живого сервиса, нет переменной окружения —
// к реестру аудита отношения не имеют и не сверяются.
func TestOtherSkipsAreIgnored(t *testing.T) {
	src := "package a\n\nfunc TestLive(t *testing.T) {\n\tt.Skip(\"TEST_REDIS_DSN не задан\")\n\tt.Skipf(\"%s не задан\", name)\n}\n"
	fsys := fstest.MapFS{
		registry:               doc(),
		"internal/a/a_test.go": goFile(src),
		"internal/a/a.go":      goFile("package a\n// t.@Skip(\"шаг 1: П0-01\") в рабочем коде не бывает пропуском\n"),
	}

	problems, err := check(fsys)

	require.NoErrorf(t, err, "сверка обязана проходить")
	assert.Emptyf(t, problems, "посторонние пропуски и не-тестовые файлы не сверяются")
}

func TestRegistryWithoutSectionFails(t *testing.T) {
	fsys := fstest.MapFS{registry: &fstest.MapFile{Data: []byte("# Реестр\n")}}

	_, err := check(fsys)

	require.Errorf(t, err, "реестр без таблицы пропусков — ошибка, а не пустой список")
}
