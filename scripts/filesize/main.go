// Command filesize проверяет NFR-03: файл уровня пакета держится в пределах
// limit строк. Проверка входит в make audit, поэтому переросший файл
// останавливает коммит так же, как упавший тест, а не всплывает на ревью.
//
// Под проверку попадают .go-файлы рабочего кода. Тесты не проверяются:
// табличный тест растёт строками таблицы, а не сущностями, и режется по
// другим правилам. Сгенерированный код не проверяется: его не правят руками.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
)

// limit — порог NFR-03. Требование говорит «примерно 250 строк»; запас до
// трёхсот оставлен под комментарии, объясняющие решение (NFR-06), — их
// резать ради счёта строк незачем.
const limit = 300

// exceptions — файлы, уже переросшие предел, и причина, по которой каждый
// пока не разрезан: что мешает резать сейчас и чем снимается запись. Запись
// без причины — ошибка: исключение обязано объяснять себя само. Список
// только убывает: файл, вернувшийся в предел, обязан уйти отсюда тем же
// коммитом, иначе проверка откажет — запись, переставшая быть нужной, тоже
// ошибка.
var exceptions = map[string]string{}

func main() {
	problems, err := check(os.DirFS("."), limit, exceptions)
	if err != nil {
		fmt.Fprintf(os.Stderr, "filesize: %v\n", err)
		os.Exit(2)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "filesize: NFR-03, предел %d строк:\n", limit)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		os.Exit(1)
	}
}

// check обходит дерево и возвращает нарушения: сначала, в порядке путей,
// переросшие файлы и записи списка исключений — без причины или о файле,
// вернувшемся в предел, — затем записи о файлах, которых больше нет.
func check(fsys fs.FS, limit int, exceptions map[string]string) ([]string, error) {
	var problems []string
	seen := map[string]bool{}
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && skipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		if isGenerated(data) {
			return nil
		}
		n := countLines(data)
		reason, listed := exceptions[path]
		switch {
		case listed:
			seen[path] = true
			switch {
			case n <= limit:
				problems = append(problems, fmt.Sprintf(
					"%s: %d строк, в пределе — запись в списке исключений («%s») больше не нужна", path, n, reason))
			case strings.TrimSpace(reason) == "":
				problems = append(problems, fmt.Sprintf(
					"%s: %d строк — запись в списке исключений не называет причины", path, n))
			}
		case n > limit:
			problems = append(problems, fmt.Sprintf("%s: %d строк — режется по сущностям (NFR-03)", path, n))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("обход дерева: %w", err)
	}

	var gone []string
	for path := range exceptions {
		if !seen[path] {
			gone = append(gone, path)
		}
	}
	slices.Sort(gone)
	for _, path := range gone {
		problems = append(problems, fmt.Sprintf(
			"%s: файла нет — запись в списке исключений («%s») больше не нужна", path, exceptions[path]))
	}
	return problems, nil
}

// skipDir — каталоги, где рабочего кода проекта нет: служебные скрытые,
// тестовые данные и артефакты сборки.
func skipDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "bin" || name == "dist"
}

// generatedRe — заголовок сгенерированного файла по соглашению Go
// (go help generate).
var generatedRe = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// isGenerated ищет заголовок только до первой строки, не являющейся
// комментарием: маркер после объявления пакета файл генерированным не делает.
func isGenerated(data []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case generatedRe.MatchString(line):
			return true
		case line == "" || strings.HasPrefix(line, "//"):
			continue
		default:
			return false
		}
	}
	return false
}

// countLines считает строки так же, как редактор: хвост без перевода строки —
// тоже строка.
func countLines(data []byte) int {
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}
