package packaging

import (
	"compress/gzip"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Пакет несёт copyright в машиночитаемом формате DEP-5: lintian и инструменты
// аудита лицензий читают его как данные. Текст MIT в нём дословно совпадает с
// LICENSE репозитория (в форме поля DEP-5: отступ в пробел, пустая строка —
// «.»): второе изложение тех же условий разошлось бы с первым.
func TestPackageShipsCopyrightInDEP5(t *testing.T) {
	dest := stage(t, "trixie", "arm64")
	paragraphs := dep5(t, string(readTree(t, dest, "/usr/share/doc/bsetup-pushd/copyright")))

	header := paragraphs[0]
	assert.Equalf(t, "https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/", header["Format"],
		"первый абзац copyright — заголовок DEP-5")
	assert.Equalf(t, "bsetup-pushd", header["Upstream-Name"], "Upstream-Name")
	assert.Containsf(t, header["Comment"], "/usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES",
		"статический бинарь несёт чужой код: copyright обязан указать, где его лицензии")

	licence, err := os.ReadFile(filepath.Join("..", "..", "LICENSE"))
	require.NoError(t, err)
	var files, text bool
	for _, p := range paragraphs[1:] {
		if p["Files"] == "*" {
			files = true
			assert.Equalf(t, "MIT", p["License"], "лицензия исходников bsetup-pushd")
			assert.Containsf(t, string(licence), "Copyright (c) "+p["Copyright"], "Copyright — тот же, что в LICENSE")
		}
		if name, body, ok := strings.Cut(p["License"], "\n"); ok && name == "MIT" {
			text = true
			assert.Equalf(t, strings.TrimSpace(string(licence)), body, "текст MIT в copyright — дословно LICENSE")
		}
	}
	assert.Truef(t, files, "в copyright нет абзаца Files: *")
	assert.Truef(t, text, "в copyright нет отдельного абзаца License: MIT с текстом лицензии")
}

// Тексты лицензий вкомпилированных модулей едут в пакете рядом с
// copyright — тот же файл, что в корне репозитория и в выпуске.
func TestPackageShipsThirdPartyLicenses(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	want, err := os.ReadFile(filepath.Join("..", "..", thirdPartyLicenses))
	require.NoError(t, err)
	assert.Equalf(t, string(want), string(readTree(t, dest, "/usr/share/doc/bsetup-pushd/"+thirdPartyLicenses)),
		"пакет обязан нести THIRD_PARTY_LICENSES репозитория")
	assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, "/usr/share/doc/bsetup-pushd/"+thirdPartyLicenses),
		"лицензии читаются всеми")
}

func TestPackageShipsChangelog(t *testing.T) {
	dest := stage(t, "trixie", "arm64")

	packed := readTree(t, dest, "/usr/share/doc/bsetup-pushd/changelog.Debian.gz")
	reader, err := gzip.NewReader(strings.NewReader(string(packed)))
	require.NoErrorf(t, err, "changelog обязан быть сжат gzip — так требует Debian Policy §12.7")
	body, err := io.ReadAll(reader)
	require.NoError(t, err)

	assert.Containsf(t, string(body), testVersion+"-1~trixie1",
		"changelog обязан называть версию собираемого пакета, вышло:\n%s", body)
	assert.Containsf(t, string(body), "trixie", "changelog обязан называть дистрибутив")
}
