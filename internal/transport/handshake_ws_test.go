package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// handshakeWith — запрос апгрейда на верный путь с верным ключом и заданными
// строками заголовков версии и подпротокола.
func handshakeWith(target string, lines ...string) string {
	proto := "HTTP/1.1"
	if len(lines) > 0 && strings.HasPrefix(lines[0], "HTTP/") {
		proto, lines = lines[0], lines[1:]
	}
	req := "GET " + target + " " + proto + "\r\nHost: portal.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
	for _, l := range lines {
		req += l + "\r\n"
	}
	return req + "\r\n"
}

// Остаток паритета рукопожатия (аудит П2-09, шаг 26): прошедший проверки
// метода, протокола, ключа, версии и пути апгрейд ws.Server.handleUpgrade
// принимает с любой записью версии, которую Number() JS читает как 8 или 13, —
// библиотека WebSocket сама знает только «13» и отвечала 400, а на апгрейд по
// HTTP/1.0 — 426, который ws тоже принимает. Подпротокол ws
// разбирает своей грамматикой (subprotocol.js): неразборный — 400 «Invalid
// Sec-WebSocket-Protocol header» после проверки пути, разборный — 101 с первым
// предложенным подпротоколом в ответе (completeUpgrade без handleProtocols).
// Векторы сняты с Node 22 и ws 8.18.3 — версией из package-lock.json
// оригинала.
func TestHandshakeAcceptsVersionsAndSubprotocolsLikeWS(t *testing.T) {
	h := newFullHarness(t)
	query := "?CHANNEL_ID=" + channelID(t, chanPrivate)
	path := "/bitrix/subws/" + query

	for _, tt := range []struct {
		name     string
		target   string
		lines    []string
		status   int
		protocol string
		text     string
	}{
		{"версия 8", path, []string{"Sec-WebSocket-Version: 8"}, 101, "", ""},
		{"версия 13.0", path, []string{"Sec-WebSocket-Version: 13.0"}, 101, "", ""},
		{"версия 0xd", path, []string{"Sec-WebSocket-Version: 0xd"}, 101, "", ""},
		{"HTTP/1.0", path, []string{"HTTP/1.0", "Sec-WebSocket-Version: 13"}, 101, "", ""},
		{"подпротокол a", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a"}, 101, "a", ""},
		{"первый из a, b", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a, b"}, 101, "a", ""},
		{"первый из b,a", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: b,a"}, 101, "b", ""},
		{"пробел перед запятой", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a ,b"}, 101, "a", ""},
		{"регистр сохраняется", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: Ab, c"}, 101, "Ab", ""},
		{"два заголовка — склейка", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a", "Sec-WebSocket-Protocol: b"}, 101, "a", ""},
		{"версия 8 с подпротоколом", path, []string{"Sec-WebSocket-Version: 8", "Sec-WebSocket-Protocol: chat"}, 101, "chat", ""},
		{"пустой подпротокол", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: "}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"пустой элемент", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a,,b"}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"повтор", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a, a"}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"пробел внутри", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a b"}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"запятая в конце", path, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a,"}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"кавычки", path, []string{"Sec-WebSocket-Version: 13", `Sec-WebSocket-Protocol: "a"`}, 400, "", "Invalid Sec-WebSocket-Protocol header"},
		{"путь раньше подпротокола", "/bitrix/subws/x" + query, []string{"Sec-WebSocket-Version: 13", "Sec-WebSocket-Protocol: a,,b"}, 400, "", "Bad Request"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := exchange(t, h.handler, handshakeWith(tt.target, tt.lines...))

			assert.Equalf(t, tt.status, got.resp.StatusCode, "статус рукопожатия, как у ws; тело: %q", got.body)
			assert.Equalf(t, tt.protocol, got.resp.Header.Get("Sec-WebSocket-Protocol"),
				"подпротокол ответа — первый предложенный, как у ws")
			if tt.status == http.StatusSwitchingProtocols {
				// Строку статуса net/http пишет версией запроса, ws — всегда
				// HTTP/1.1; клиент WebSocket смотрит на код и заголовки
				// (ADR-0052).
				wantProto := "HTTP/1.1"
				if strings.HasPrefix(tt.lines[0], "HTTP/") {
					wantProto = tt.lines[0]
				}
				assert.Equalf(t, wantProto, got.resp.Proto, "строка статуса ответа 101")
				return
			}
			assert.Equalf(t, tt.text, strings.TrimSpace(got.body), "текст отказа ws")
			assert.Equalf(t, "text/html", got.resp.Header.Get("Content-Type"), "сырой ответ abortHandshake")
		})
	}
}
