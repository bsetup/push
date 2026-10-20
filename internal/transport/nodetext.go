package transport

import (
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Строки запроса так, как их получает оригинал: параметры query и тело
// текстовой публикации. Node отдаёт обработчику JS-строки, и каждое из
// преобразований ниже видно клиенту — расхождение с ним значит, что тот же
// запрос у нас и у оригинала обслуживается по-разному.

// searchParams — параметры запроса так, как их читает оригинал:
// new URLSearchParams(request.url.split('?')[1]) (connection.js:24-25,
// routing.js:313-314). От url.ParseQuery это отличается трижды, и все три
// раза видно клиенту (аудит П11-13): query — часть request-target между первым
// и вторым «?», а не всё после первого; пара с «;» или битой
// последовательностью «%» не выбрасывается, а читается как есть (WHATWG
// application/x-www-form-urlencoded); невалидный после раскодирования UTF-8
// заменяется на U+FFFD тем же декодером, что и тело (nodeString). Request-
// target к этому моменту — только видимые символы ASCII (parser.go).
func searchParams(r *http.Request) url.Values {
	parts := strings.SplitN(target(r), "?", 3)
	values := url.Values{}
	if len(parts) < 2 {
		return values
	}
	for _, pair := range strings.Split(parts[1], "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		key := formDecode(name)
		values[key] = append(values[key], formDecode(value))
	}
	return values
}

// formDecode раскодирует имя или значение пары по WHATWG: «+» — пробел,
// «%» с двумя hex-цифрами — байт, всё прочее — как есть.
func formDecode(s string) string {
	if !strings.ContainsAny(s, "+%") {
		return nodeString([]byte(s))
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '+':
			b = append(b, ' ')
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			b = append(b, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
		default:
			b = append(b, c)
		}
	}
	return nodeString(b)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

// nodeString — тело запроса строкой так же, как его получает оригинал:
// requestBody.toString() (routing.js:123) декодирует UTF-8 и заменяет каждую
// максимальную неполную последовательность на U+FFFD (алгоритм декодера
// WHATWG). Байты не в UTF-8 как есть превращали сообщение в «ядовитое»:
// protobuf не кодирует такую строку, и хранилища на sqlite и redis его не
// записывали (П2-06, П5-13). strings.ToValidUTF8 сводит в один U+FFFD весь
// подряд идущий мусор и с оригиналом расходится: «\xc0\xaf» у Node — два
// U+FFFD.
func nodeString(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r != utf8.RuneError {
			out.Write(b[:size])
			b = b[size:]
			continue
		}
		// Честно записанный U+FFFD сюда тоже попадает и выходит собой же:
		// его три байта — целая последовательность.
		out.WriteRune(utf8.RuneError)
		b = b[maximalSubpart(b):]
	}
	return out.String()
}

// maximalSubpart — длина максимальной части неполной последовательности в
// начале b: ведущий байт и продолжения, допустимые на своих местах (у E0, ED,
// F0, F4 — суженные границы второго байта). Байт, который не может начинать
// последовательность, — часть длиной один.
func maximalSubpart(b []byte) int {
	lo, hi := byte(0x80), byte(0xBF)
	need := 0
	switch lead := b[0]; {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead >= 0xE0 && lead <= 0xEF:
		need = 2
		if lead == 0xE0 {
			lo = 0xA0
		}
		if lead == 0xED {
			hi = 0x9F
		}
	case lead >= 0xF0 && lead <= 0xF4:
		need = 3
		if lead == 0xF0 {
			lo = 0x90
		}
		if lead == 0xF4 {
			hi = 0x8F
		}
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}
