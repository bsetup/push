package transport

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Сторож апгрейда WebSocket на слушателе с маршрутом sub: у оригинала любой
// запрос, который Node считает апгрейдом, уходит ws.Server.handleUpgrade
// (server.js:72-98), и тот отказывает сырым ответом abortHandshake всему, что
// не прошло его проверок (docs/compatibility.md §1.2).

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

// isWebSocketUpgrade распознаёт апгрейд именно до WebSocket.
func isWebSocketUpgrade(r *http.Request) bool {
	return nodeUpgrade(r) && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// handshakeVerdict — отказ, которым ws.Server.handleUpgrade оригинала ответил
// бы на апгрейд, в его порядке (websocket-server.js:241-268): метод, протокол в
// Upgrade, ключ, версия, путь. Нулевой статус — апгрейд проходит дальше, к
// библиотеке WebSocket. Версию 8 ws принимает, coder/websocket — нет: такой
// апгрейд на верном пути получит отказ уже библиотеки (docs/compatibility.md
// §8.1).
func handshakeVerdict(r *http.Request, path string) (int, string) {
	switch {
	case r.Method != http.MethodGet:
		return http.StatusMethodNotAllowed, "Invalid HTTP method"
	case !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return http.StatusBadRequest, "Invalid Upgrade header"
	case !wsKeyRe.MatchString(joinedHeader(r, "Sec-WebSocket-Key")):
		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Key header"
	case !wsVersionAccepted(joinedHeader(r, "Sec-WebSocket-Version")):
		return http.StatusBadRequest, "Missing or invalid Sec-WebSocket-Version header"
	case rawPath(r) != path:
		return http.StatusBadRequest, http.StatusText(http.StatusBadRequest)
	}
	return 0, ""
}

// wsKeyRe — грамматика ключа рукопожатия у ws (keyRegex).
var wsKeyRe = regexp.MustCompile(`^[+/0-9A-Za-z]{22}==$`)

// joinedHeader — значение заголовка так, как его видит Node: повторы
// неизвестного ему заголовка склеиваются через «, ».
func joinedHeader(r *http.Request, name string) string {
	return strings.Join(r.Header.Values(name), ", ")
}

// wsVersionAccepted — проверка версии у ws: +значение равно 8 или 13. Унарный
// плюс JS — Number(): пробельные символы по краям снимаются (строка заголовка у
// Node — latin1, и байт 0xA0, NBSP, — тоже пробел), пустая строка — 0, «0x»,
// «0o», «0b» — целое в своём основании, прочее — десятичная запись с дробью и
// порядком («13.0», «1.3e1»). Знак перед «0x» и «_» в числе Number не
// принимает.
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
