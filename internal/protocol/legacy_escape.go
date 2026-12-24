package protocol

import "strings"

// Регулярка клиента не проходит через LF, CR, U+2028 и U+2029 и режет тело на маркерах (ADR-0062).

// Префикс маркера не перекрывается сам с собой: решётка только первая.
const legacyMarkerPrefix = "#!NGINXNM"

const (
	lineSepLead = "\xe2\x80"
	lineSepLast = 0xa8
	paraSepLast = 0xa9
)

const (
	jsonEscape    = `\` + "u"
	hashEscape    = jsonEscape + "0023"
	lineSepEscape = jsonEscape + "2028"
	paraSepEscape = jsonEscape + "2029"

	hashGrowth = len(hashEscape) - 1
	sepGrowth  = len(lineSepEscape) - len(lineSepLead) - 1
)

func legacyGrowth(body string) int {
	growth := strings.Count(body, legacyMarkerPrefix) * hashGrowth
	for i := indexLineSep(body, 0); i >= 0; i = indexLineSep(body, i+len(lineSepLead)+1) {
		growth += sepGrowth
	}
	return growth
}

func hasEscapes(body string) bool {
	return indexMarker(body, 0) >= 0 || indexLineSep(body, 0) >= 0
}

func appendLegacyBody(dst []byte, body string, escapes bool) []byte {
	if !escapes && !hasLineBreak(body) {
		return append(dst, body...)
	}
	start := len(dst)
	dst = appendEscapes(dst, body)
	blankLineBreaks(dst[start:])
	return dst
}

// Каждый вид замены ищется от предыдущего совпадения, чтобы избежать квадратичного поиска.
func appendEscapes(dst []byte, body string) []byte {
	at := 0
	marker, sep := indexMarker(body, 0), indexLineSep(body, 0)
	for marker >= 0 || sep >= 0 {
		if sep < 0 || (marker >= 0 && marker < sep) {
			dst = append(dst, body[at:marker]...)
			dst = append(dst, hashEscape...)
			at = marker + 1
			marker = indexMarker(body, marker+len(legacyMarkerPrefix))
			continue
		}
		dst = append(dst, body[at:sep]...)
		if body[sep+len(lineSepLead)] == paraSepLast {
			dst = append(dst, paraSepEscape...)
		} else {
			dst = append(dst, lineSepEscape...)
		}
		at = sep + len(lineSepLead) + 1
		sep = indexLineSep(body, at)
	}
	return append(dst, body[at:]...)
}

func indexMarker(s string, from int) int {
	if i := strings.Index(s[from:], legacyMarkerPrefix); i >= 0 {
		return from + i
	}
	return -1
}

// Первый байт разделителей общий с другими символами UTF-8; совпадение проверяется целиком.
func indexLineSep(s string, from int) int {
	for from < len(s) {
		i := nearIndexByte(s[from:], lineSepLead[0])
		if i < 0 {
			return -1
		}
		at := from + i
		if isLineSep(s[at:]) {
			return at
		}
		from = at + 1
	}
	return -1
}

const nearBytes = 8

// Короткий цикл дешевле IndexByte при близких совпадениях (ADR-0062).
func nearIndexByte(s string, c byte) int {
	n := min(len(s), nearBytes)
	for i := range n {
		if s[i] == c {
			return i
		}
	}
	if i := strings.IndexByte(s[n:], c); i >= 0 {
		return n + i
	}
	return -1
}

func isLineSep(s string) bool {
	if len(s) <= len(lineSepLead) || !strings.HasPrefix(s, lineSepLead) {
		return false
	}
	last := s[len(lineSepLead)]
	return last == lineSepLast || last == paraSepLast
}

func hasLineBreak(s string) bool {
	return strings.IndexByte(s, '\n') >= 0 || strings.IndexByte(s, '\r') >= 0
}

// Линейный проход не зависит от плотности переводов строк.
func blankLineBreaks(b []byte) {
	for i, c := range b {
		if c == '\n' || c == '\r' {
			b[i] = ' '
		}
	}
}
