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

func files(contents map[string]string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		body, ok := contents[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(body), nil
	}
}

func noNotices(string) ([]string, error) { return nil, nil }

func TestRenderCarriesLicenseTextOfEveryLibraryAndTheStandardLibrary(t *testing.T) {
	libs := []library{
		{
			Name:    "example.org/a",
			Module:  "example.org/a",
			Version: "v1.0.0",
			License: "MIT",
			URL:     "https://example.org/a/LICENSE",
			Path:    "/m/a/LICENSE",
		},
		{
			Name:    "example.org/b/sub",
			Module:  "example.org/b",
			Version: "v2.1.0",
			License: "BSD-3-Clause",
			URL:     "https://example.org/b/LICENSE",
			Path:    "/m/b/LICENSE",
		},
	}
	read := files(map[string]string{"/m/a/LICENSE": "текст MIT\n\n", "/m/b/LICENSE": "текст BSD"})

	var out bytes.Buffer
	require.NoError(t, render(&out, libs, stdlibInfo{Version: "go1.26.9", Text: "текст Go"}, read, noNotices))

	for _, want := range []string{
		"example.org/a v1.0.0\nЛицензия: MIT\nТекст лицензии: https://example.org/a/LICENSE\n",
		"\n\nтекст MIT\n",
		"example.org/b/sub v2.1.0\nЛицензия: BSD-3-Clause\n",
		"\n\nтекст BSD\n",
		"std go1.26.9\nЛицензия: BSD-3-Clause\n",
		"\n\nтекст Go\n",
	} {
		assert.Containsf(t, out.String(), want, "в THIRD_PARTY_LICENSES нет фрагмента %q:\n%s", want, out.String())
	}
	assert.NotContainsf(t, out.String(), "Исходный код", "у разрешительных лицензий ссылка на исходники не нужна")
}

// MPL-2.0 §3.2: распространяющий исполняемую форму сообщает, где взять
// исходный код. Ссылка — архив модуля той самой версии в зеркале модулей Go;
// путь модуля в нём экранируется (заглавная буква — «!» и строчная).
func TestRenderPointsMPLModulesToTheirSourceArchive(t *testing.T) {
	libs := []library{{Name: "github.com/Go-SQL/mysql", Module: "github.com/Go-SQL/mysql", Version: "v1.10.1",
		License: "MPL-2.0", URL: "u", Path: "/m/LICENSE"}}

	var out bytes.Buffer
	require.NoError(
		t,
		render(&out, libs, stdlibInfo{Version: "go1.26.9"}, files(map[string]string{"/m/LICENSE": "MPL"}), noNotices),
	)

	assert.Containsf(
		t,
		out.String(),
		"Исходный код (MPL-2.0, §3.2): https://proxy.golang.org/github.com/!go-!s!q!l/mysql/@v/v1.10.1.zip\n",
		"модуль под MPL-2.0 обязан нести ссылку на исходный код своей версии:\n%s",
		out.String(),
	)
}

// Apache-2.0 §4(d): уведомления NOTICE распространяются вместе с работой;
// лицензии встроенного в модуль чужого кода (musl в modernc.org/libc) — тоже.
func TestRenderAppendsNoticesFoundNextToTheLicense(t *testing.T) {
	libs := []library{
		{
			Name:    "example.org/p",
			Module:  "example.org/p",
			Version: "v0.1.0",
			License: "Apache-2.0",
			URL:     "u",
			Path:    "/m/p/LICENSE",
		},
	}
	read := files(map[string]string{"/m/p/LICENSE": "Apache", "/m/p/NOTICE": "Copyright The P Authors"})
	notices := func(license string) ([]string, error) {
		require.Equal(t, "/m/p/LICENSE", license)
		return []string{"/m/p/NOTICE"}, nil
	}

	var out bytes.Buffer
	require.NoError(t, render(&out, libs, stdlibInfo{Version: "go1.26.9"}, read, notices))

	assert.Containsf(
		t,
		out.String(),
		"\n--- NOTICE ---\n\nCopyright The P Authors\n",
		"NOTICE обязан ехать рядом с лицензией:\n%s",
		out.String(),
	)
}

// docs/dependencies.md §7: GPL, AGPL и нераспознанная лицензия — отказ, а не
// запись в файл: поставка с такой зависимостью нарушила бы правило проекта.
func TestRenderRefusesLicenseOutsideTheAllowedList(t *testing.T) {
	for _, license := range []string{"GPL-3.0", "AGPL-3.0", "Unknown"} {
		t.Run(license, func(t *testing.T) {
			libs := []library{
				{Name: "example.org/x", Module: "example.org/x", Version: "v1.0.0", License: license, Path: "/m/LICENSE"},
			}

			err := render(&bytes.Buffer{}, libs, stdlibInfo{}, files(map[string]string{"/m/LICENSE": "x"}), noNotices)

			require.Errorf(t, err, "лицензия %s обязана отвергаться", license)
			assert.Containsf(t, err.Error(), "не входит в разрешённые", "отказ обязан назвать причину: %v", err)
		})
	}
}

func TestRenderRefusesUnreadableLicense(t *testing.T) {
	libs := []library{
		{Name: "example.org/x", Module: "example.org/x", Version: "v1.0.0", License: "MIT", Path: "/нет/LICENSE"},
	}

	err := render(&bytes.Buffer{}, libs, stdlibInfo{}, files(nil), noNotices)

	require.Error(t, err)
	assert.ErrorIsf(t, err, os.ErrNotExist, "отказ обязан нести причину чтения: %v", err)
}

func TestModuleOfPicksTheLongestModulePrefix(t *testing.T) {
	modules := []string{"github.com/prometheus/client_golang", "github.com/prometheus/client_golang/v2", "github.com/x/y"}

	assert.Equal(t, "github.com/prometheus/client_golang",
		moduleOf("github.com/prometheus/client_golang/internal/github.com/golang/gddo/httputil", modules))
	assert.Equal(
		t,
		"github.com/prometheus/client_golang/v2",
		moduleOf("github.com/prometheus/client_golang/v2/x", modules),
	)
	assert.Equal(t, "github.com/x/y", moduleOf("github.com/x/y", modules))
	assert.Emptyf(t, moduleOf("github.com/x/yz", modules), "префикс обязан кончаться на границе сегмента пути")
}

func TestNoticeFilesFindsNoticesButNotTheLicenseItself(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"LICENSE", "NOTICE", "LICENSE-3RD-PARTY.md", "LICENSE-SQLITE", "AUTHORS", "PATENTS", "README.md", "license.go"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644))
	}

	found, err := noticeFiles(filepath.Join(dir, "LICENSE"))
	require.NoError(t, err)

	var names []string
	for _, f := range found {
		names = append(names, filepath.Base(f))
	}
	assert.Equalf(t, []string{"LICENSE-3RD-PARTY.md", "LICENSE-SQLITE", "NOTICE"}, names,
		"уведомления — NOTICE и LICENSE-*, но не сама лицензия, не исходники и не README: %s", strings.Join(names, ", "))
}
