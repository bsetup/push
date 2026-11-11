package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const thirdPartyLicenses = "THIRD_PARTY_LICENSES"

// licenseEntry — запись THIRD_PARTY_LICENSES: заголовок «библиотека версия»
// под разделителем, лицензия и тело до следующего разделителя.
type licenseEntry struct {
	Name, Version, License, Body string
}

func licenseEntries(t *testing.T) []licenseEntry {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("..", "..", thirdPartyLicenses))
	require.NoErrorf(t, err, "%s обязан лежать в корне репозитория — его собирает make licenses", thirdPartyLicenses)

	sections := strings.Split(string(body), strings.Repeat("=", 80)+"\n")
	require.Greaterf(t, len(sections), 1, "в %s нет ни одной записи", thirdPartyLicenses)

	var entries []licenseEntry
	for _, s := range sections[1:] {
		lines := strings.SplitN(s, "\n", 3)
		require.Lenf(t, lines, 3, "запись %q оборвана", s)
		name, version, ok := strings.Cut(lines[0], " ")
		require.Truef(t, ok, "заголовок записи %q не вида «библиотека версия»", lines[0])
		license, ok := strings.CutPrefix(lines[1], "Лицензия: ")
		require.Truef(t, ok, "вторая строка записи %q не вида «Лицензия: …»", lines[1])
		entries = append(entries, licenseEntry{Name: name, Version: version, License: license, Body: lines[2]})
	}
	return entries
}

// buildModules — модули, вкомпилированные в бинарь поставки на платформе,
// путь → версия.
func buildModules(t *testing.T, goarch string) map[string]string {
	t.Helper()

	cmd := exec.Command(
		"go",
		"list",
		"-deps",
		"-f",
		"{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}",
		"./cmd/bsetup-pushd",
	)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED=0")
	out, err := cmd.Output()
	require.NoErrorf(t, err, "go list -deps для linux/%s", goarch)

	modules := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, version, ok := strings.Cut(line, " ")
		require.Truef(t, ok, "строка go list %q", line)
		modules[path] = version
	}
	return modules
}

// Б7 (П10-02, П1-04): в поставку уходит текст лицензии каждого модуля,
// вкомпилированного в бинарь. Проверка — против настоящей сборки: модуль,
// добавленный или обновлённый без make licenses, краснеет здесь, а не в
// претензии правообладателя.
func TestThirdPartyLicensesCoverEveryModuleOfTheBuild(t *testing.T) {
	entries := licenseEntries(t)

	for _, goarch := range []string{"amd64", "arm64"} {
		t.Run("linux/"+goarch, func(t *testing.T) {
			for module, version := range buildModules(t, goarch) {
				var found bool
				for _, e := range entries {
					if (e.Name == module || strings.HasPrefix(e.Name, module+"/")) && e.Version == version {
						found = true
					}
				}
				assert.Truef(t, found, "модуля %s %s нет в %s — make licenses", module, version, thirdPartyLicenses)
			}
		})
	}
}

// Обратная сторона: запись без модуля в сборке — лицензия того, чего в бинаре
// нет, или устаревшая версия после обновления.
func TestThirdPartyLicensesListNothingOutsideTheBuild(t *testing.T) {
	amd64, arm64 := buildModules(t, "amd64"), buildModules(t, "arm64")

	for _, e := range licenseEntries(t) {
		if e.Name == "std" {
			continue
		}
		var found bool
		for _, modules := range []map[string]string{amd64, arm64} {
			for module, version := range modules {
				if (e.Name == module || strings.HasPrefix(e.Name, module+"/")) && e.Version == version {
					found = true
				}
			}
		}
		assert.Truef(t, found, "запись %s %s не соответствует ни одному модулю сборки — make licenses", e.Name, e.Version)
	}
}

// Статический бинарь несёт и стандартную библиотеку Go — её лицензия
// (BSD-3-Clause, «воспроизводить уведомление в бинарной форме») тоже
// поставляется, с версией тулчейна, закреплённой в go.mod.
func TestThirdPartyLicensesCarryTheGoStandardLibrary(t *testing.T) {
	gomod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	require.NoError(t, err)
	toolchain := regexp.MustCompile(`(?m)^toolchain (go\S+)$`).FindSubmatch(gomod)
	require.NotNilf(t, toolchain, "go.mod обязан закреплять тулчейн директивой toolchain")

	var std *licenseEntry
	entries := licenseEntries(t)
	for i := range entries {
		if entries[i].Name == "std" {
			std = &entries[i]
		}
	}
	require.NotNilf(t, std, "в %s нет записи стандартной библиотеки Go", thirdPartyLicenses)
	assert.Equalf(t, string(toolchain[1]), std.Version, "лицензия стандартной библиотеки — от тулчейна сборки")
	assert.Equalf(t, "BSD-3-Clause", std.License, "лицензия стандартной библиотеки Go")
	assert.Containsf(t, std.Body, "The Go Authors", "текст лицензии Go обязан нести уведомление об авторских правах")
}

// Каждая запись несёт текст лицензии, а модуль под MPL-2.0 — ссылку на
// исходный код вкомпилированной версии (MPL-2.0 §3.2). Ссылка строится тем же
// правилом, что у генератора (scripts/licenses): путь модуля — не библиотеки,
// которая бывает его подкаталогом, — с экранированием заглавных букв зеркала
// модулей Go («!» и строчная).
func TestThirdPartyLicensesCarryTextsAndSourceForMPL(t *testing.T) {
	modules := buildModules(t, "amd64")
	for module, version := range buildModules(t, "arm64") {
		modules[module] = version
	}

	for _, e := range licenseEntries(t) {
		_, text, ok := strings.Cut(e.Body, strings.Repeat("-", 80)+"\n")
		require.Truef(t, ok, "запись %s без разделителя перед текстом лицензии", e.Name)
		assert.Greaterf(t, len(strings.TrimSpace(text)), 100, "текст лицензии %s %s пуст или обрезан", e.Name, e.Version)

		if e.License != "MPL-2.0" {
			continue
		}
		module := ""
		for m := range modules {
			if (e.Name == m || strings.HasPrefix(e.Name, m+"/")) && len(m) > len(module) {
				module = m
			}
		}
		require.NotEmptyf(t, module, "библиотека %s под MPL-2.0 не принадлежит модулю сборки", e.Name)
		assert.Containsf(
			t,
			e.Body,
			"Исходный код (MPL-2.0, §3.2): https://proxy.golang.org/"+escapeModulePath(module)+"/@v/"+e.Version+".zip\n",
			"модуль %s под MPL-2.0 обязан нести ссылку на исходный код своей версии",
			module,
		)
	}
}

// escapeModulePath — путь модуля в зеркале модулей Go: заглавная буква —
// «!» и строчная (golang.org/x/mod/module.EscapePath).
func escapeModulePath(module string) string {
	var b strings.Builder
	for _, r := range module {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestEscapeModulePathFollowsTheModuleMirror(t *testing.T) {
	assert.Equal(t, "github.com/!burnt!sushi/toml", escapeModulePath("github.com/BurntSushi/toml"))
	assert.Equal(t, "github.com/go-sql-driver/mysql", escapeModulePath("github.com/go-sql-driver/mysql"))
}
