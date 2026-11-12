package transport

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handshakeWith — запрос апгрейда на верный путь с верным ключом и заданными
// строками заголовков версии и подпротокола.
func handshakeWith(target string, lines ...string) string {
	proto := "HTTP/1.1"
	if len(lines) > 0 && strings.HasPrefix(lines[0], "HTTP/") {
		proto, lines = lines[0], lines[1:]
	}
	var req strings.Builder
	req.WriteString("GET " + target + " " + proto + "\r\nHost: portal.example\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
	for _, l := range lines {
		req.WriteString(l + "\r\n")
	}
	req.WriteString("\r\n")
	return req.String()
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

// Рукопожатие, которое ws принял бы, обязано давать рабочую сессию, а не только
// строку 101: на версии 8 и после апгрейда по HTTP/1.0 клиентский ping получает
// pong с той же полезной нагрузкой (RFC 6455 §5.5.2) — кадры у версий 8 и 13
// одни, и библиотека ведёт сессию так же, как на «13» и HTTP/1.1.
func TestUpgradedSessionWorksOnVersion8AndHTTP10(t *testing.T) {
	h := newFullHarness(t)
	path := "/bitrix/subws/?CHANNEL_ID=" + channelID(t, chanPrivate)

	for _, tt := range []struct {
		name  string
		lines []string
	}{
		{"версия 8", []string{"Sec-WebSocket-Version: 8"}},
		{"HTTP/1.0", []string{"HTTP/1.0", "Sec-WebSocket-Version: 13"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := rawConn(t, h.handler)
			_, err := io.WriteString(conn, handshakeWith(path, tt.lines...))
			require.NoErrorf(t, err, "рукопожатие уходит")
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			require.NoErrorf(t, err, "ответ на рукопожатие читается")
			require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд принят")

			// Кадр клиента маскируется (RFC 6455 §5.3): ping с нагрузкой «ws».
			mask := [4]byte{1, 2, 3, 4}
			frame := []byte{0x89, 0x80 | 2, mask[0], mask[1], mask[2], mask[3], 'w' ^ mask[0], 's' ^ mask[1]}
			_, err = conn.Write(frame)
			require.NoErrorf(t, err, "ping уходит")

			head := make([]byte, 2)
			_, err = io.ReadFull(br, head)
			require.NoErrorf(t, err, "ответный кадр читается")
			assert.Equalf(t, byte(0x8A), head[0], "ответ на ping — pong (FIN, opcode 0xA)")
			payload := make([]byte, head[1]&0x7f)
			_, err = io.ReadFull(br, payload)
			require.NoErrorf(t, err, "нагрузка pong читается")
			assert.Equalf(t, "ws", string(payload), "pong несёт нагрузку ping")
		})
	}
}
