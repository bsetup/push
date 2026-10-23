package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoErrorf(t, err, "testdata/%s", name)
	return body
}

// Финальная проверка, Ф-В6: cyclonedx-gomod пишет в SBOM хеши собственного
// бинаря, а тот собран go install под ОС сборщика и с путями его кеша
// модулей, — SBOM одного тега на двух машинах расходился. Нормализация
// убирает их и не трогает больше ни байта: порядок ключей, отступ и
// экранирование — как у генератора.
func TestNormalizeDropsOnlyTheToolHashes(t *testing.T) {
	got, err := normalize(fixture(t, "tool.cdx.json"))

	require.NoError(t, err)
	assert.Equalf(t, string(fixture(t, "want.cdx.json")), string(got),
		"нормализованный SBOM — вывод генератора без metadata.tools[].hashes, байт в байт")
}

// Два SBOM одной сборки, у которых генератор собран по-разному (другой кеш
// модулей, другая ОС), после нормализации совпадают.
func TestSBOMsOfTwoToolBuildsBecomeTheSame(t *testing.T) {
	first := fixture(t, "tool.cdx.json")
	second := bytes.Replace(first,
		[]byte("a2452e53228bff51432c7080ca2166acf99f870f149a864eafd9edac5ecb0a4f"),
		[]byte("9bf968fe0000000000000000000000000000000000000000000000000000beef"), 1)
	require.NotEqualf(t, string(first), string(second), "подмена хеша инструмента в образце не применилась")

	a, err := normalize(first)
	require.NoError(t, err)
	b, err := normalize(second)
	require.NoError(t, err)
	assert.Equalf(t, string(a), string(b), "SBOM двух сборок генератора обязаны совпасть после нормализации")
}

func TestNormalizeIsIdempotent(t *testing.T) {
	once, err := normalize(fixture(t, "tool.cdx.json"))
	require.NoError(t, err)
	twice, err := normalize(once)

	require.NoError(t, err)
	assert.Equalf(t, string(once), string(twice), "повторная нормализация ничего не меняет")
}

// CycloneDX 1.5 и новее разрешает и объектную форму metadata.tools —
// {"components": [...]}; генератор вправе перейти на неё новой версией, и
// хеши оттуда тоже убираются.
func TestNormalizeDropsHashesOfToolComponents(t *testing.T) {
	in := `{"bomFormat":"CycloneDX","specVersion":"1.6","metadata":{"tools":{"components":[` +
		`{"type":"application","name":"cyclonedx-gomod","hashes":[{"alg":"SHA-256","content":"aa"}],"version":"v2"}]}},"components":[]}`

	got, err := normalize([]byte(in))

	require.NoError(t, err)
	assert.NotContainsf(t, string(got), "hashes", "хеши инструмента в объектной форме tools обязаны уйти:\n%s", got)
	assert.Containsf(t, string(got), `"version": "v2"`, "остальное о генераторе остаётся:\n%s", got)
}

// Хеши компонентов — модулей сборки — и есть содержимое SBOM: они не
// трогаются.
func TestNormalizeKeepsComponentHashes(t *testing.T) {
	got, err := normalize(fixture(t, "tool.cdx.json"))

	require.NoError(t, err)
	assert.Containsf(t, string(got), "72b9d5a8e892e23a9895e1ddf6f68a67e1cab477e59678092223a9369a09b23a",
		"хеш модуля filippo.io/edwards25519 обязан остаться")
}

func TestNormalizeRefusesWhatIsNotCycloneDX(t *testing.T) {
	for _, in := range []string{`{"bomFormat":"SPDX"}`, `[1,2]`, `{"bomFormat":"CycloneDX"} {}`, `{"bomFormat":`} {
		_, err := normalize([]byte(in))
		assert.Errorf(t, err, "не SBOM CycloneDX — отказ: %s", in)
	}
}

// inspect печатает версию основного компонента и платформу сборки — их
// сверяет самопроверка выпуска (scripts/release.sh).
func TestInspectPrintsVersionAndPlatform(t *testing.T) {
	got, err := inspect(fixture(t, "want.cdx.json"))

	require.NoError(t, err)
	assert.Equalf(t, "v1.0.0-rc.3.0.20261022215232-1dfa8044c237 linux/amd64", strings.TrimSpace(got),
		"версия основного компонента и GOOS/GOARCH его свойств")
}

func TestInspectRefusesSBOMWithoutPlatform(t *testing.T) {
	_, err := inspect([]byte(`{"bomFormat":"CycloneDX","metadata":{"component":{"version":"v1.0.0"}}}`))
	assert.Errorf(t, err, "SBOM без GOOS/GOARCH основного компонента — отказ")
}
