package transport

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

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

func isWebSocketUpgrade(r *http.Request) bool {
	return nodeUpgrade(r) && upgradesToWebSocket(r)
}

// Node сравнивает latin1 без Unicode-свёртки регистра; EqualFold здесь неверен.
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

func isTokenChar(c byte) bool {
	return c > ' ' && c < 0x7f && !strings.ContainsRune(`"(),/:;<=>?@[\]{}`, rune(c))
}

const headerWSProtocol = "Sec-WebSocket-Protocol"

const wsVersionRefusal = "Missing or invalid Sec-WebSocket-Version header"

const wsVersions = "13, 8"

var wsKeyRe = regexp.MustCompile(`^[+/0-9A-Za-z]{22}==$`)

func joinedHeader(r *http.Request, name string) string {
	return strings.Join(r.Header.Values(name), ", ")
}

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
		return false
	}
	v, err := strconv.ParseFloat(s, 64)
	return err == nil && (v == 8 || v == 13)
}
