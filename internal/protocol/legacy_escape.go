package protocol

import "strings"

// Замены в теле легаси-кадра (ADR-0062). Клиент режет поток не разбором JSON,
// а регуляркой /#!NGINXNMS!#(.*?)#!NGINXNME!#/gm (pull.js,
// connector/src/codec/legacy.js) и отдаёт кусок между маркерами JSON.parse.
// Маркер внутри тела режет кадр на два, а точка JavaScript не проходит через
// LF, CR, U+2028 и U+2029, и кадр с ними регулярка не находит вовсе. Поэтому
// тело в кадре меняется ровно в трёх местах:
//
//   - решётка в начале подстроки #!NGINXNM — общего префикса обоих маркеров —
//     пишется своим JSON-escape: обратная косая, буква u, цифры 0023;
//   - U+2028 и U+2029 — своими JSON-escape, с цифрами 2028 и 2029;
//   - LF и CR — пробелом.
//
// В одном JSON-значении решётка и U+2028/U+2029 стоят только внутри строк, где
// escape даёт то же значение, а LF и CR — только пробельные символы между
// лексемами: значение тела у клиента не меняется. Тело, которое не JSON,
// бывает только у доверенного /pub/: недоверенное json.Valid проверяет до
// замен (ADR-0057), а json_encode портала такого не пишет. Обычно клиент его
// не разбирает и после замен (docs/compatibility.md §6.3), но сырой LF или CR
// внутри строки JSON и обратная косая перед маркером или разделителем строк
// делают тело JSON только заменами: такой кадр раньше
// терялся, а теперь доходит с изменённым значением — пробелом вместо перевода
// строки, буквальными символами escape вместо решётки или разделителя.
// Хранимое тело и двоичный режим не меняются: замены делаются только при
// сборке кадра.

// legacyMarkerPrefix — общий префикс LegacyBegin и LegacyEnd. Сам с собой он
// не перекрывается: решётка в нём одна и стоит первой.
const legacyMarkerPrefix = "#!NGINXNM"

// U+2028 и U+2029 в UTF-8: общие первые два байта и различающий последний.
const (
	lineSepLead = "\xe2\x80"
	lineSepLast = 0xa8
	paraSepLast = 0xa9
)

// Строки замен. Начало escape собрано из двух символов склейкой, а не одним
// литералом: так в исходнике видны сами символы escape, а не символ, в который
// его декодировал бы редактор (это ловит TestLegacyEscapesExactBytes).
const (
	jsonEscape    = `\` + "u"
	hashEscape    = jsonEscape + "0023"
	lineSepEscape = jsonEscape + "2028"
	paraSepEscape = jsonEscape + "2029"

	// Рост тела на одну замену: решётка — один байт, разделитель — три.
	hashGrowth = len(hashEscape) - 1
	sepGrowth  = len(lineSepEscape) - len(lineSepLead) - 1
)

// legacyGrowth — на сколько байт замены удлиняют тело: +5 на маркер, +3 на
// U+2028 и на U+2029; LF и CR меняются на пробел без роста.
func legacyGrowth(body string) int {
	growth := strings.Count(body, legacyMarkerPrefix) * hashGrowth
	for i := indexLineSep(body, 0); i >= 0; i = indexLineSep(body, i+len(lineSepLead)+1) {
		growth += sepGrowth
	}
	return growth
}

// hasEscapes сообщает, есть ли в теле маркер или разделитель строк — то, что
// удлиняет тело при замене. Поиск обрывается на первом.
func hasEscapes(body string) bool {
	return indexMarker(body, 0) >= 0 || indexLineSep(body, 0) >= 0
}

// appendLegacyBody дописывает к dst тело с заменами; escapes — hasEscapes(body).
// Тело без замен — почти любое: маркеров в нём нет, а JSON.stringify браузера
// и json_encode портала переводов строк не пишут, — копируется одним append.
func appendLegacyBody(dst []byte, body string, escapes bool) []byte {
	if !escapes && !hasLineBreak(body) {
		return append(dst, body...)
	}
	start := len(dst)
	dst = appendEscapes(dst, body)
	blankLineBreaks(dst[start:])
	return dst
}

// appendEscapes копирует тело кусками между заменами решётки маркера и
// разделителей строк. Следующая замена каждого вида ищется, только когда
// записана предыдущая того же вида: каждый байт тела просматривается не больше
// раза на вид, и тело из сотен тысяч замен не делает сборку квадратичной.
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

// indexMarker — позиция первого префикса маркера в s не раньше from, -1 —
// если его нет.
func indexMarker(s string, from int) int {
	if i := strings.Index(s[from:], legacyMarkerPrefix); i >= 0 {
		return from + i
	}
	return -1
}

// indexLineSep — позиция первого U+2028 или U+2029 в s не раньше from, -1 —
// если их нет. Ищется первый байт, а он общий у разделителей с тире,
// многоточием и кавычками “”, поэтому совпадение проверяется целиком.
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

// nearBytes — сколько байт nearIndexByte проверяет сам, прежде чем позвать
// IndexByte.
const nearBytes = 8

// nearIndexByte — strings.IndexByte, который первые nearBytes байт проверяет
// простым циклом. В тексте, густом на тире или разделителях, следующий
// кандидат — через пару байт, а вызов IndexByte на таком отрезке в разы
// дороже самой проверки: без ближнего просмотра тело из одних тире
// кодировалось вчетверо дольше (замер — в ADR-0062).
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

// isLineSep сообщает, начинается ли s с U+2028 или U+2029.
func isLineSep(s string) bool {
	if len(s) <= len(lineSepLead) || !strings.HasPrefix(s, lineSepLead) {
		return false
	}
	last := s[len(lineSepLead)]
	return last == lineSepLast || last == paraSepLast
}

// hasLineBreak сообщает, есть ли в s LF или CR.
func hasLineBreak(s string) bool {
	return strings.IndexByte(s, '\n') >= 0 || strings.IndexByte(s, '\r') >= 0
}

// blankLineBreaks заменяет на месте LF и CR пробелом. Простой цикл, а не
// IndexByte на каждое вхождение: его цена не зависит от того, как густо стоят
// переводы строк, и сюда попадает только тело с заменами.
func blankLineBreaks(b []byte) {
	for i, c := range b {
		if c == '\n' || c == '\r' {
			b[i] = ' '
		}
	}
}
