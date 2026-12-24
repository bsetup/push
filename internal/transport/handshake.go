package transport

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Сторож апгрейда WebSocket на слушателе с маршрутом sub: у оригинала любой
// запрос, который Node считает апгрейдом, уходит ws.Server.handleUpgrade
// (server.js:72-90), и тот отказывает сырым ответом abortHandshake всему, что
// не прошло его проверок (site/content/docs/compatibility/routes.md §1.2).

// nodeUpgrade — считает ли запрос апгрейдом разборщик Node (llhttp): заголовок
// Upgrade есть, а среди токенов Connection есть «upgrade». Connection — список
// через запятую, и токен в нём может стоять не первым и после пробела
// («keep-alive, Upgrade»). Протокол в Upgrade тут не важен: его проверяет уже
// библиотека ws.
func nodeUpgrade(r *http.Request) bool {
	if len(r.Header.Values("Upgrade")) == 0 {
		return false
	}
	for _, line := range r.Header.Values(headerConnection) {
		for _, token := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// isWebSocketUpgrade распознаёт апгрейд до WebSocket.
func isWebSocketUpgrade(r *http.Request) bool {
	return nodeUpgrade(r) && upgradesToWebSocket(r)
}

// upgradesToWebSocket — проверка протокола у ws: req.headers.upgrade,
// приведённый toLowerCase, равен «websocket». Повторы заголовка Upgrade Node
// склеивает через «, » (matchKnownFields), и два «websocket» подряд — уже не
// websocket. Строка заголовка у Node — latin1, поэтому регистр снимается
// только у ASCII: strings.EqualFold сочла бы «webſocket» и «websocKet» со
// знаком кельвина тем же словом, а ws — нет.
func upgradesToWebSocket(r *http.Request) bool {
	const want = "websocket"
	got := joinedHeader(r, "Upgrade")
	if len(got) != len(want) {
		return false
	}
	for i := range len(want) {
		c := got[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != want[i] {
			return false
		}
	}
	return true
}

// handshakeVerdict — отказ, которым ws.Server.handleUpgrade оригинала ответил
// бы на апгрейд, в его порядке (websocket-server.js:241-283): метод, протокол в
// Upgrade, ключ, версия, путь, подпротоколы. Нулевой статус — апгрейд проходит
// дальше, к библиотеке WebSocket; версию, которую ws принял бы иначе чем «13»
// (8, «13.0»), обработчик ей подаёт как «13» (site/content/docs/compatibility/routes.md §1.2).
// Прошедшему апгрейду возвращается и первый предложенный подпротокол: заголовок
// разбирается здесь один раз, и обработчик берёт его отсюда (withSubprotocol).
func handshakeVerdict(r *http.Request, path string) (status int, text, subprotocol string) {
	switch {
	case r.Method != http.MethodGet:
		return http.StatusMethodNotAllowed, "Invalid HTTP method", ""
	case !upgradesToWebSocket(r):
		return http.StatusBadRequest, "Invalid Upgrade header", ""
	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):
		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header", ""
	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):
		return http.StatusBadRequest, wsVersionRefusal, ""
	case rawPath(r) != path:
		return http.StatusBadRequest, http.StatusText(http.StatusBadRequest), ""
	}
	first, ok := firstSubprotocol(r)
	if !ok {
		return http.StatusBadRequest, "Invalid Sec-WebSocket-Protocol header", ""
	}
	return 0, "", first
}

// firstSubprotocol разбирает Sec-WebSocket-Protocol грамматикой ws
// (subprotocol.js, после проверки пути — websocket-server.js:272-283):
// токены RFC 7230 через запятую, пробел и табуляция — только вокруг них, без
// пустых элементов и повторов; повторы заголовка Node склеивает через «, ».
// Возвращает первый предложенный подпротокол — его ws без handleProtocols и
// отдаёт в ответе (completeUpgrade, websocket-server.js:390-401). Заголовка
// нет — ("", true); пустое значение ws не разбирает — отказ, как и у него.
func firstSubprotocol(r *http.Request) (string, bool) {
	if len(r.Header.Values(headerWSProtocol)) == 0 {
		return "", true
	}
	header := joinedHeader(r, headerWSProtocol)
	seen := map[string]bool{}
	var first string
	take := func(p string) bool {
		if seen[p] {
			return false
		}
		seen[p] = true
		if first == "" {
			first = p
		}
		return true
	}
	start, end := -1, -1
	for i := range len(header) {
		c := header[i]
		switch {
		case end == -1 && isTokenChar(c):
			if start == -1 {
				start = i
			}
		case i != 0 && (c == ' ' || c == '\t'):
			if end == -1 && start != -1 {
				end = i
			}
		case c == ',' && start != -1:
			if end == -1 {
				end = i
			}
			if !take(header[start:end]) {
				return "", false
			}
			start, end = -1, -1
		default:
			return "", false
		}
	}
	if start == -1 || end != -1 || !take(header[start:]) {
		return "", false
	}
	return first, true
}

// isTokenChar — tchar RFC 7230, таблица tokenChars у ws: видимый ASCII без
// разделителей.
func isTokenChar(c byte) bool {
	return c > ' ' && c < 0x7f && !strings.ContainsRune(`"(),/:;<=>?@[\]{}`, rune(c))
}

// headerWSProtocol — заголовок подпротоколов рукопожатия.
const headerWSProtocol = "Sec-WebSocket-Protocol"

// wsVersionRefusal — текст отказа по версии. Только этот отказ ws дополняет
// заголовком Sec-WebSocket-Version со списком версий, которые принимает
// (websocket-server.js:259-264), как велит RFC 6455 §4.4: writeHandshakeRefusal
// узнаёт его по тексту.
const wsVersionRefusal = "Missing or invalid Sec-WebSocket-Version header"

// wsVersions — значение Sec-WebSocket-Version в отказе по версии, как у ws.
const wsVersions = "13, 8"

// wsKeyRe — грамматика ключа рукопожатия у ws (keyRegex).
var wsKeyRe = regexp.MustCompile(`^[+/0-9A-Za-z]{22}==$`)

// joinedHeader — значение заголовка так, как его видит Node: повторы
// неизвестного ему заголовка склеиваются через «, ».
func joinedHeader(r *http.Request, name string) string {
	return strings.Join(r.Header.Values(name), ", ")
}

// wsVersionAccepted — проверка версии у ws: +значение равно 8 или 13. Унарный
// плюс JS — это Number(): пробельные символы по краям снимаются (строка
// заголовка у Node в latin1, и байт 0xA0, NBSP, тоже пробел), пустая строка
// даёт 0, «0x», «0o», «0b» задают целое в своём основании, прочее разбирается
// как десятичная запись с дробью и порядком («13.0», «1.3e1»). Знак перед
// «0x» и «_» в числе Number не принимает.
func wsVersionAccepted(raw string) bool {
	isSpace := func(c byte) bool { return strings.IndexByte(" \t\n\v\f\r\xa0", c) >= 0 }
	s := raw
	for s != "" && isSpace(s[0]) {
		s = s[1:]
	}
	for s != "" && isSpace(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	if len(s) > 2 && s[0] == '0' {
		if base, ok := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[s[1]]; ok {
			n, err := strconv.ParseUint(s[2:], base, 64)
			return err == nil && (n == 8 || n == 13)
		}
	}
	if s == "" || strings.ContainsAny(s, "_xXpP") {
		return false // пустая строка — 0
	}
	v, err := strconv.ParseFloat(s, 64)
	return err == nil && (v == 8 || v == 13)
}
