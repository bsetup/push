// Command auditskips сверяет пропущенные тесты-доказательства с реестром
// аудита docs/plans/02-audit.md. Тест, доказывающий ещё не исправленный
// дефект, пропускается вызовом t.Skip("шаг N: ID"), а реестр перечисляет такие
// тесты таблицей «Тесты, ждущие своего шага». Шаг, исправивший дефект, снимает
// пропуск и строку реестра одним коммитом; разошедшиеся список и код — отказ
// make audit, а не наблюдение на ревью.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	registryPath = "docs/plans/02-audit.md"
	sectionTitle = "## Тесты, ждущие своего шага"
)

func main() {
	problems, err := check(os.DirFS("."))
	if err != nil {
		fmt.Fprintf(os.Stderr, "auditskips: %v\n", err)
		os.Exit(2)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "auditskips: пропуски тестов расходятся с %s:\n", registryPath)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		os.Exit(1)
	}
}

// skip — один пропуск: тест верхнего уровня, файл и причина «шаг N: ID».
type skip struct {
	test, file, reason string
}

func (s skip) String() string { return fmt.Sprintf("%s (%s): %s", s.test, s.file, s.reason) }

var (
	rowRe = regexp.MustCompile(
		"^\\|\\s*`([A-Za-z0-9_]+)`\\s*\\|\\s*`([^`]+)`\\s*\\|\\s*(шаг \\d+: [^|\\s]+)\\s*\\|\\s*$",
	)
	funcRe   = regexp.MustCompile(`^func ([A-Za-z0-9_]+)\(`)
	skipRe   = regexp.MustCompile(`t\.Skip\("шаг (\d+): ([^"\s]+)"\)`)
	markerRe = regexp.MustCompile(`t\.Skipf?\("шаг`)
)

// check возвращает расхождения реестра и кода в порядке строк.
func check(fsys fs.FS) ([]string, error) {
	listed, err := readRegistry(fsys, registryPath)
	if err != nil {
		return nil, err
	}
	found, problems, err := scanTests(fsys)
	if err != nil {
		return nil, err
	}

	for _, s := range found {
		if !slices.Contains(listed, s) {
			problems = append(problems, fmt.Sprintf("пропуск %s есть в коде, а строки о нём нет в реестре", s))
		}
	}
	for _, s := range listed {
		if !slices.Contains(found, s) {
			problems = append(problems, fmt.Sprintf("строка реестра %s есть, а пропуска нет в коде", s))
		}
	}
	return problems, nil
}

// readRegistry читает таблицу пропусков реестра.
func readRegistry(fsys fs.FS, registry string) ([]skip, error) {
	data, err := fs.ReadFile(fsys, registry)
	if err != nil {
		return nil, fmt.Errorf("реестр: %w", err)
	}
	var (
		rows    []skip
		inside  bool
		present bool
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.TrimSpace(line) == sectionTitle:
			inside, present = true, true
			continue
		case inside && strings.HasPrefix(line, "## "):
			inside = false
		}
		if !inside {
			continue
		}
		if m := rowRe.FindStringSubmatch(line); m != nil {
			rows = append(rows, skip{test: m[1], file: m[2], reason: m[3]})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("реестр: %w", err)
	}
	if !present {
		return nil, errors.New("в реестре нет раздела «" + strings.TrimPrefix(sectionTitle, "## ") + "»")
	}
	return rows, nil
}

// scanTests находит пропуски «шаг N: ID» во всех тестовых файлах, включая
// файлы за тегами сборки: сверка текстовая, тег ей безразличен.
func scanTests(fsys fs.FS) (found []skip, problems []string, err error) {
	err = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		current := ""
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if m := funcRe.FindStringSubmatch(line); m != nil {
				current = m[1]
			}
			if !markerRe.MatchString(line) {
				continue
			}
			m := skipRe.FindStringSubmatch(line)
			if m == nil {
				problems = append(problems, fmt.Sprintf("%s:%d: пропуск не по формату t.Skip(\"шаг N: ID\")", path, n))
				continue
			}
			s := skip{test: current, file: path, reason: "шаг " + m[1] + ": " + m[2]}
			if !slices.Contains(found, s) {
				found = append(found, s)
			}
		}
		return sc.Err()
	})
	if err != nil {
		return nil, nil, fmt.Errorf("обход тестов: %w", err)
	}
	return found, problems, nil
}
