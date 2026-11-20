// Command licenses собирает THIRD_PARTY_LICENSES: тексты лицензий и
// уведомлений всего, что вкомпилировано в бинарь bsetup-pushd:
//
//	go run ./scripts/licenses -tool bin/tools/go-licenses -out THIRD_PARTY_LICENSES
//
// Состав и лицензии библиотек определяет go-licenses (закреплённая версия
// ставится make licenses). Состав зависит от платформы, поэтому go-licenses
// запускается отдельно для каждой платформы поставки. Сверх того, что
// go-licenses отдаёт сам, команда кладёт рядом с лицензией уведомления из
// того же каталога (NOTICE по Apache-2.0 §4(d); LICENSE-3RD-PARTY и подобные
// содержат код, встроенный в модуль), ссылку на исходный код модулей под
// MPL-2.0 (§3.2) и лицензию стандартной библиотеки Go, которая тоже
// вкомпилирована в статический бинарь. Лицензия вне разрешённых
// docs/dependencies.md §7 — отказ.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
)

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

	// Ctrl-C обрывает и дочерние go и go-licenses: контекст привязан к
	// командам.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, *tool, *out, *pkg, strings.Split(*platforms, ","))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "licenses:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, tool, out, pkg string, platforms []string) error {
	byName := map[string]library{}
	for _, platform := range platforms {
		goos, goarch, ok := strings.Cut(platform, "/")
		if !ok {
			return fmt.Errorf("платформа %q не вида os/arch", platform)
		}
		libs, err := report(ctx, tool, pkg, goos, goarch)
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

	std, err := stdlib(ctx)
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
func report(ctx context.Context, tool, pkg, goos, goarch string) ([]library, error) {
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
	cmd := exec.CommandContext( //nolint:gosec // G204: путь к инструменту и пакет задаёт Makefile
		ctx,
		tool,
		"report",
		"--ignore",
		"bsetup-push",
		"--template",
		tpl.Name(),
		pkg,
	)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go-licenses на %s/%s: %w\n%s", goos, goarch, err, stderr.String())
	}

	modules, err := moduleList(ctx, pkg, env)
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
func moduleList(ctx context.Context, pkg string, env []string) ([]string, error) {
	cmd := exec.CommandContext( //nolint:gosec // G204: пакет задаёт Makefile, команда — go list
		ctx,
		"go",
		"list",
		"-deps",
		"-f",
		"{{with .Module}}{{.Path}}{{end}}",
		pkg,
	)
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

func stdlib(ctx context.Context) (stdlibInfo, error) {
	out, err := exec.CommandContext(ctx, "go", "env", "GOVERSION", "GOROOT").Output()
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
