// Command licenses собирает THIRD_PARTY_LICENSES — тексты лицензий и
// уведомлений всего, что вкомпилировано в бинарь bsetup-pushd (шаг 25, Б7):
//
//	go run ./scripts/licenses -tool bin/tools/go-licenses -out THIRD_PARTY_LICENSES
//
// Состав и лицензии библиотек определяет go-licenses (закреплённая версия
// ставится make licenses) отдельно для каждой платформы поставки — набор
// модулей у linux и darwin разный. Сверх того, что go-licenses отдаёт сам,
// команда кладёт рядом с лицензией уведомления из того же каталога (NOTICE —
// Apache-2.0 §4(d); LICENSE-3RD-PARTY и подобные — код, встроенный в модуль),
// ссылку на исходный код модулей под MPL-2.0 (§3.2) и лицензию стандартной
// библиотеки Go, которая тоже вкомпилирована в статический бинарь. Лицензия
// вне разрешённых docs/dependencies.md §7 — отказ.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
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

// library — запись отчёта go-licenses: библиотека — каталог с файлом
// лицензии, обычно корень модуля.
type library struct {
	Name, Version, License, URL, Path string
	// Module — модуль, которому библиотека принадлежит.
	Module string
}

// template — отчёт go-licenses построчно, поля через табуляцию.
const template = "{{range .}}{{.Name}}\t{{.Version}}\t{{.LicenseName}}\t{{.LicenseURL}}\t{{.LicensePath}}\n{{end}}"

func main() {
	tool := flag.String("tool", "go-licenses", "путь к go-licenses")
	out := flag.String("out", "THIRD_PARTY_LICENSES", "куда писать")
	pkg := flag.String("pkg", "./cmd/bsetup-pushd", "главный пакет")
	platforms := flag.String("platforms", "linux/amd64,linux/arm64", "платформы поставки")
	flag.Parse()

	if err := run(*tool, *out, *pkg, strings.Split(*platforms, ",")); err != nil {
		fmt.Fprintln(os.Stderr, "licenses:", err)
		os.Exit(1)
	}
}

func run(tool, out, pkg string, platforms []string) error {
	byName := map[string]library{}
	for _, platform := range platforms {
		goos, goarch, ok := strings.Cut(platform, "/")
		if !ok {
			return fmt.Errorf("платформа %q не вида os/arch", platform)
		}
		libs, err := report(tool, pkg, goos, goarch)
		if err != nil {
			return err
		}
		for _, lib := range libs {
			if prev, seen := byName[lib.Name]; seen && prev != lib {
				return fmt.Errorf("%s на %s расходится с другой платформой: %+v против %+v", lib.Name, platform, lib, prev)
			}
			byName[lib.Name] = lib
		}
	}

	libs := make([]library, 0, len(byName))
	for _, lib := range byName {
		libs = append(libs, lib)
	}
	sort.Slice(libs, func(i, j int) bool { return libs[i].Name < libs[j].Name })

	std, err := stdlib()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := render(&buf, libs, std, os.ReadFile, noticeFiles); err != nil {
		return err
	}
	// Файл репозитория и поставки: его читают все, кто получил бинарь.
	return os.WriteFile(out, buf.Bytes(), 0o644) //nolint:gosec // G306: файл лицензий публичен по назначению
}

// report — библиотеки, вкомпилированные в pkg на платформе, с модулем каждой.
func report(tool, pkg, goos, goarch string) ([]library, error) {
	tpl, err := os.CreateTemp("", "licenses-*.tpl")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tpl.Name()) }()
	if _, werr := tpl.WriteString(template); werr != nil {
		return nil, werr
	}
	if cerr := tpl.Close(); cerr != nil {
		return nil, cerr
	}

	env := append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	// Свой модуль не отчитывается: его лицензия — LICENSE рядом.
	cmd := exec.Command(tool, "report", "--ignore", "bsetup-push", "--template", tpl.Name(), pkg) //nolint:gosec // G204: путь к инструменту и пакет задаёт Makefile
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go-licenses на %s/%s: %w\n%s", goos, goarch, err, stderr.String())
	}

	modules, err := moduleList(pkg, env)
	if err != nil {
		return nil, err
	}

	var libs []library
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), "\t")
		if len(fields) != 5 {
			return nil, fmt.Errorf("строка отчёта go-licenses %q — не пять полей", scanner.Text())
		}
		lib := library{Name: fields[0], Version: fields[1], License: fields[2], URL: fields[3], Path: fields[4]}
		if lib.Module = moduleOf(lib.Name, modules); lib.Module == "" {
			return nil, fmt.Errorf("библиотека %s не принадлежит ни одному модулю сборки", lib.Name)
		}
		libs = append(libs, lib)
	}
	return libs, scanner.Err()
}

// moduleList — пути модулей, вкомпилированных в pkg.
func moduleList(pkg string, env []string) ([]string, error) {
	cmd := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{.Path}}{{end}}", pkg)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("go list: %w\n%s", err, exit.Stderr)
		}
		return nil, fmt.Errorf("go list: %w", err)
	}
	return strings.Fields(string(out)), nil
}

// moduleOf — самый длинный путь модуля, префиксом которого служит name.
func moduleOf(name string, modules []string) string {
	best := ""
	for _, m := range modules {
		if (name == m || strings.HasPrefix(name, m+"/")) && len(m) > len(best) {
			best = m
		}
	}
	return best
}

// stdlibInfo — версия тулчейна и текст лицензии стандартной библиотеки.
type stdlibInfo struct{ Version, Text string }

func stdlib() (stdlibInfo, error) {
	out, err := exec.Command("go", "env", "GOVERSION", "GOROOT").Output()
	if err != nil {
		return stdlibInfo{}, fmt.Errorf("go env: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return stdlibInfo{}, fmt.Errorf("go env: неожиданный вывод %q", out)
	}
	text, err := os.ReadFile(filepath.Join(lines[1], "LICENSE"))
	if err != nil {
		return stdlibInfo{}, fmt.Errorf("лицензия стандартной библиотеки: %w", err)
	}
	return stdlibInfo{Version: lines[0], Text: string(text)}, nil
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

// sourceArchive — архив исходного кода модуля той самой версии в зеркале
// модулей Go: неизменяем и сверяется с go.sum.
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
