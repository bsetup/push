package main

import (
	"bufio"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// lineSet — номера новых строк файла; nil — новыми считаются все.
type lineSet map[int]bool

// hunkRe — заголовок фрагмента git diff -U0: «@@ -a[,b] +c[,d] @@».
var hunkRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// parseHunks собирает номера добавленных строк из заголовков фрагментов
// git diff -U0 одного файла; прочие строки вывода — пути, сами строки — не
// читаются. Фрагмент «+c,0» строк не добавляет: это чистое удаление.
func parseHunks(diff string) lineSet {
	added := lineSet{}
	for line := range strings.Lines(diff) {
		m := hunkRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		start, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		for n := start; n < start+count; n++ {
			added[n] = true
		}
	}
	return added
}

// check возвращает новые строки длиннее limit знаков — «файл:строка: N
// знаков» в порядке путей и строк. Блоки кода (``` и ~~~), строки таблиц,
// заголовки и строки без места для переноса не проверяются.
func check(fsys fs.FS, added map[string]lineSet, limit int) ([]string, error) {
	paths := make([]string, 0, len(added))
	for path := range added {
		paths = append(paths, path)
	}
	slices.Sort(paths)

	var problems []string
	for _, path := range paths {
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return nil, fmt.Errorf("чтение %s: %w", path, err)
		}
		lines := added[path]
		fence := ""
		sc := bufio.NewScanner(strings.NewReader(string(data)))
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for n := 1; sc.Scan(); n++ {
			text := sc.Text()
			trimmed := strings.TrimLeft(text, " ")
			if marker := fenceMarker(trimmed); marker != "" {
				switch {
				case fence == "":
					fence = marker
				case strings.HasPrefix(trimmed, fence):
					fence = ""
				}
				continue
			}
			if fence != "" || (lines != nil && !lines[n]) {
				continue
			}
			width := utf8.RuneCountInString(text)
			if width <= limit || !wrappable(trimmed) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s:%d: %d знаков", path, n, width))
		}
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("чтение %s: %w", path, err)
		}
	}
	return problems, nil
}

// fenceMarker — «```» или «~~~», если строка открывает или закрывает блок
// кода, иначе пусто.
func fenceMarker(trimmed string) string {
	for _, marker := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, marker) {
			return marker
		}
	}
	return ""
}

// listMarkerRe — маркер пункта списка: «- », «* », «1. ».
var listMarkerRe = regexp.MustCompile(`^(?:[-*+]|\d+[.)]) `)

// wrappable — строку можно перенести: это не строка таблицы и не заголовок, и
// после маркера списка в ней есть пробел. Строку из одного длинного слова —
// ссылки или пути — перенос короче не сделает.
func wrappable(trimmed string) bool {
	if strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "#") {
		return false
	}
	body := listMarkerRe.ReplaceAllString(trimmed, "")
	return strings.Contains(strings.TrimSpace(body), " ")
}
