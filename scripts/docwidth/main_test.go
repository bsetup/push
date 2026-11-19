package main

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLimit = 20

// Добавленные строки берутся из заголовков фрагментов git diff -U0: «+c,d» —
// d строк с c, «+c» — одна, «+c,0» — ни одной (чистое удаление). Строки
// путей и сами строки диффа не разбираются: префикс «w/» вместо «b/» или
// строка «+@@ …» в тексте документа номеров не меняют.
func TestDiffHunksGiveAddedLines(t *testing.T) {
	diff := "diff --git w/docs/a b.md i/docs/a b.md\n--- i/docs/a b.md\t\n+++ w/docs/a b.md\t\n" +
		"@@ -3,2 +3,3 @@\n-x\n-y\n+x\n+@@ -1 +99 @@\n+z\n@@ -10 +11 @@\n-q\n+q\n@@ -20,4 +21,0 @@\n-a\n-b\n-c\n-d\n"

	added := parseHunks(diff)

	assert.Equalf(t, lineSet{3: true, 4: true, 5: true, 11: true}, added,
		"добавлены строки 3–5 и 11, удаление строк не добавляет")
}

// Вывод --name-status -z: у переименования и копии — два пути, у прочих —
// один; пробел и кавычка в имени разбор не ломают.
func TestNameStatusKeepsPathsVerbatim(t *testing.T) {
	out := "M\x00docs/a b.md\x00A\x00q\"x.md\x00R087\x00old.md\x00new name.md\x00C075\x00src.md\x00copy.md\x00"

	changes, err := parseNameStatus(out)

	require.NoErrorf(t, err, "вывод git обязан разбираться")
	assert.Equalf(t, []change{
		{status: 'M', path: "docs/a b.md"},
		{status: 'A', path: `q"x.md`},
		{status: 'R', old: "old.md", path: "new name.md"},
		{status: 'C', old: "src.md", path: "copy.md"},
	}, changes, "статусы и пути — как в выводе")
}

// Оборванный вывод — ошибка, а не молча потерянный файл.
func TestTruncatedNameStatusIsAnError(t *testing.T) {
	_, err := parseNameStatus("R100\x00old.md\x00")

	require.Errorf(t, err, "переименование без нового пути обязано давать ошибку")
	assert.Containsf(t, err.Error(), "R100", "ошибка называет запись: %v", err)
}

// Длинная новая строка — отказ с файлом, номером и шириной; та же длина у
// строки, которой правка не касалась, отказа не даёт.
func TestOnlyAddedLongLinesAreReported(t *testing.T) {
	long := strings.Repeat("слово ", 4) // 24 знака, 48 байт
	fsys := fstest.MapFS{"docs/a.md": {Data: []byte("коротко\n" + long + "\n" + long + "\n")}}

	problems, err := check(fsys, map[string]lineSet{"docs/a.md": {3: true}}, testLimit)

	require.NoErrorf(t, err, "чтение файла обязано проходить")
	assert.Equalf(t, []string{"docs/a.md:3: 24 знаков"}, problems, "в отчёте — только новая длинная строка")
}

// Ширина — в знаках: строка из 20 кириллических знаков (40 байт) в предел
// укладывается.
func TestWidthIsCountedInCharactersNotBytes(t *testing.T) {
	fsys := fstest.MapFS{"a.md": {Data: []byte(strings.Repeat("я", 10) + " " + strings.Repeat("ю", 9) + "\n")}}

	problems, err := check(fsys, map[string]lineSet{"a.md": nil}, testLimit)

	require.NoErrorf(t, err, "чтение файла обязано проходить")
	assert.Emptyf(t, problems, "20 знаков кириллицы — в пределе 20, хотя это 40 байт")
}

// Таблица, блок кода, заголовок и строка без места для переноса не
// переносятся — и не проверяются; обычный абзац и пункт списка — да.
func TestUnwrappableLinesAreSkipped(t *testing.T) {
	long := "очень длинная строка абзаца"
	src := strings.Join([]string{
		"| " + long + " | " + long + " |",
		"```sh",
		"echo " + long,
		"```",
		"## " + long,
		"https://example.org/" + strings.Repeat("x", 30),
		"- `" + strings.Repeat("y", 30) + "`",
		long,
		"- " + long,
	}, "\n") + "\n"
	fsys := fstest.MapFS{"a.md": {Data: []byte(src)}}

	problems, err := check(fsys, map[string]lineSet{"a.md": nil}, testLimit)

	require.NoErrorf(t, err, "чтение файла обязано проходить")
	assert.Equalf(t, []string{"a.md:8: 27 знаков", "a.md:9: 29 знаков"}, problems,
		"в отчёте — только абзац и пункт списка")
}

// Блок кода, открытый «~~~», не закрывается «```» внутри него.
func TestFenceClosesOnlyWithItsOwnMarker(t *testing.T) {
	long := "очень длинная строка внутри блока"
	src := "~~~\n```\n" + long + "\n~~~\n" + long + "\n"
	fsys := fstest.MapFS{"a.md": {Data: []byte(src)}}

	problems, err := check(fsys, map[string]lineSet{"a.md": nil}, testLimit)

	require.NoErrorf(t, err, "чтение файла обязано проходить")
	assert.Equalf(t, []string{"a.md:5: 33 знаков"}, problems, "строка 3 — в блоке ~~~, строка 5 — после него")
}

// Файл из списка, которого нет, — ошибка, а не пустой отчёт: проверка не
// молчит о том, чего не прочла.
func TestMissingFileIsAnError(t *testing.T) {
	_, err := check(fstest.MapFS{}, map[string]lineSet{"gone.md": nil}, testLimit)

	require.Errorf(t, err, "отсутствующий файл обязан давать ошибку")
	assert.Containsf(t, err.Error(), "gone.md", "ошибка называет файл: %v", err)
}
