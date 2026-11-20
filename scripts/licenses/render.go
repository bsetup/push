package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// allowed — лицензии, разрешённые docs/dependencies.md §7. Значение — нужна
// ли ссылка на исходный код (копилефт уровня файла, MPL-2.0 §3.2).
var allowed = map[string]bool{
	"MIT":          false,
	"ISC":          false,
	"BSD-2-Clause": false,
	"BSD-3-Clause": false,
	"Apache-2.0":   false,
	"MPL-2.0":      true,
}

// noticeName — уведомления рядом с лицензией: NOTICE (Apache-2.0 §4(d)) и
// лицензии встроенного в модуль чужого кода (LICENSE-3RD-PARTY.md,
// LICENSE-SQLITE…).
var noticeName = regexp.MustCompile(`(?i)^(notice(\.(txt|md))?|(licen[sc]e|copying)[-_].+)$`)

// noticeFiles — файлы уведомлений в каталоге лицензии, кроме неё самой.
func noticeFiles(license string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(license))
	if err != nil {
		return nil, err
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() || e.Name() == filepath.Base(license) || !noticeName.MatchString(e.Name()) {
			continue
		}
		found = append(found, filepath.Join(filepath.Dir(license), e.Name()))
	}
	sort.Strings(found)
	return found, nil
}

// sourceArchive — архив исходного кода модуля указанной версии в зеркале
// модулей Go: он неизменяем и сверяется с go.sum.
func sourceArchive(module, version string) string {
	var b strings.Builder
	for _, r := range module {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return "https://proxy.golang.org/" + b.String() + "/@v/" + version + ".zip"
}

const rule = "================================================================================"

func render(w io.Writer, libs []library, std stdlibInfo,
	read func(string) ([]byte, error), notices func(string) ([]string, error)) error {
	fmt.Fprintf(w, `Сторонние компоненты bsetup-pushd

Бинарь bsetup-pushd статический: в него вкомпилированы стандартная
библиотека Go и модули ниже — для linux/amd64 и linux/arm64. Лицензии
определил go-licenses, файл собран make licenses; лицензия самого
bsetup-pushd — LICENSE (MIT). Для каждого компонента — лицензия, ссылка на
её текст у источника, сам текст и уведомления из того же каталога; для
модулей под MPL-2.0 — архив исходного кода вкомпилированной версии.

`)
	for _, lib := range libs {
		fmt.Fprintf(w, "  %-60s %s\n", lib.Name+" "+lib.Version, lib.License)
	}
	fmt.Fprintf(w, "  %-60s %s\n", "std "+std.Version, "BSD-3-Clause")

	for _, lib := range libs {
		source, ok := allowed[lib.License]
		if !ok {
			return fmt.Errorf("лицензия %q библиотеки %s не входит в разрешённые docs/dependencies.md §7", lib.License, lib.Name)
		}
		text, err := read(lib.Path)
		if err != nil {
			return fmt.Errorf("текст лицензии %s: %w", lib.Name, err)
		}
		fmt.Fprintf(w, "\n%s\n%s %s\nЛицензия: %s\nТекст лицензии: %s\n", rule, lib.Name, lib.Version, lib.License, lib.URL)
		if source {
			fmt.Fprintf(w, "Исходный код (%s, §3.2): %s\n", lib.License, sourceArchive(lib.Module, lib.Version))
		}
		fmt.Fprintf(w, "%s\n\n%s\n", strings.Repeat("-", len(rule)), strings.TrimRight(string(text), "\n"))

		found, err := notices(lib.Path)
		if err != nil {
			return fmt.Errorf("уведомления %s: %w", lib.Name, err)
		}
		for _, path := range found {
			body, err := read(path)
			if err != nil {
				return fmt.Errorf("уведомление %s: %w", path, err)
			}
			fmt.Fprintf(w, "\n--- %s ---\n\n%s\n", filepath.Base(path), strings.TrimRight(string(body), "\n"))
		}
	}

	fmt.Fprintf(w, "\n%s\nstd %s\nЛицензия: BSD-3-Clause\nТекст лицензии: https://go.dev/LICENSE\n%s\n\n%s\n",
		rule, std.Version, strings.Repeat("-", len(rule)), strings.TrimRight(std.Text, "\n"))
	return nil
}
