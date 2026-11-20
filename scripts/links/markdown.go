package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// link — ссылка документа: строка (с единицы) и цель как записана.
type link struct {
	line   int
	target string
}

var (
	inlineLinkRe = regexp.MustCompile(`\]\(\s*<?([^)\s>]+)>?(?:\s+"[^"]*")?\s*\)`)
	autoLinkRe   = regexp.MustCompile(`<(https?://[^>\s]+)>`)
	refDefRe     = regexp.MustCompile(`^\s{0,3}\[[^\]]+\]:\s*<?(\S+?)>?(?:\s+"[^"]*")?\s*$`)
	headingRe    = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*\s*$`)
	textLinkRe   = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
)

// links — ссылки документа вне блоков кода и вне `кода` в строке: пример
// команды или конфигурации ссылкой документа не считается.
func links(src string) []link {
	var out []link
	for n, line := range proseLines(src) {
		if line == "" {
			continue
		}
		for _, re := range []*regexp.Regexp{inlineLinkRe, autoLinkRe, refDefRe} {
			for _, m := range re.FindAllStringSubmatch(line, -1) {
				out = append(out, link{line: n + 1, target: m[1]})
			}
		}
	}
	return out
}

// headingAnchors — якоря заголовков документа так, как их строит GitHub:
// нижний регистр, без знаков препинания (кроме «-» и «_»), пробелы — «-»,
// повтор того же якоря получает суффикс «-1», «-2».
func headingAnchors(src string) []string {
	var anchors []string
	seen := map[string]int{}
	lines := strings.Split(src, "\n")
	for i, inCode := range codeMask(lines) {
		m := headingRe.FindStringSubmatch(lines[i])
		if inCode || m == nil {
			continue
		}
		// Текст `кода` в заголовке входит в якорь, сами кавычки — нет.
		slug := slugify(strings.ReplaceAll(textLinkRe.ReplaceAllString(m[1], "$1"), "`", ""))
		if n := seen[slug]; n > 0 {
			anchors = append(anchors, fmt.Sprintf("%s-%d", slug, n))
		} else {
			anchors = append(anchors, slug)
		}
		seen[slug]++
	}
	return anchors
}

func slugify(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Mn, r) ||
			unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Pc, r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// proseLines — строки документа, где блоки кода заменены пустыми строками, а
// `код` в строке вырезан; номера строк сохраняются.
func proseLines(src string) []string {
	lines := strings.Split(src, "\n")
	for i, inCode := range codeMask(lines) {
		if inCode {
			lines[i] = ""
		} else {
			lines[i] = stripCodeSpans(lines[i])
		}
	}
	return lines
}

// codeMask отмечает строки блоков кода — от открывающей ``` или ~~~ (в том
// числе с отступом элемента списка) до закрывающей той же длины или длиннее.
func codeMask(lines []string) []bool {
	mask := make([]bool, len(lines))
	fence := ""
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case fence != "":
			mask[i] = true
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			mask[i] = true
			n := 0
			for n < len(trimmed) && trimmed[n] == trimmed[0] {
				n++
			}
			fence = trimmed[:n]
		}
	}
	return mask
}

// stripCodeSpans вырезает `код` строки: серия из n обратных кавычек
// закрывается ближайшей серией той же длины, незакрытая остаётся текстом.
func stripCodeSpans(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		n := 0
		for i+n < len(line) && line[i+n] == '`' {
			n++
		}
		closing := closingRun(line[i+n:], n)
		if closing < 0 {
			b.WriteString(line[i : i+n])
			i += n
			continue
		}
		i += n + closing + n
	}
	return b.String()
}

// closingRun — смещение серии ровно из n обратных кавычек в s или -1.
func closingRun(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		m := 0
		for i+m < len(s) && s[i+m] == '`' {
			m++
		}
		if m == n {
			return i
		}
		i += m
	}
	return -1
}
