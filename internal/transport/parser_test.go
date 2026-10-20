package transport

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawReply — ответ живого слушателя на запрос, отправленный байтами как есть:
// net/http-клиент не пошлёт ни строчный метод, ни байт вне ASCII в пути, а
// разборщик сервера обязан увидеть именно их.
type rawReply struct {
	resp *http.Response
	body string
	conn net.Conn
}

// closed сообщает, закрыл ли сервер соединение после ответа. Соединение,
// оставленное открытым, отвечает только по сроку чтения, поэтому спрашивается
// это лишь там, где закрытие ожидается.
func (r rawReply) closed() bool {
	_, err := r.conn.Read(make([]byte, 1))
	return err == io.EOF
}

// exchange отправляет запрос байтами и читает ответ.
func exchange(t *testing.T, h http.Handler, request string) rawReply {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(conn, request)
	require.NoErrorf(t, err, "запрос уходит")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "ответ на %q читается", request)
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа читается")
	return rawReply{resp: resp, body: string(raw), conn: conn}
}

// Запрос, которого оригинал не получил бы вовсе, отвергается до роутера тем же
// ответом, что у разборщика HTTP Node (llhttp): 400 без тела и без CORS, с
// закрытием соединения (_http_server.js, badRequestResponse). Метод Node знает
// только из своего списка и только в верхнем регистре, а в request-target
// допускает лишь видимые символы ASCII; net/http терпимее в обоих местах.
func TestRequestNodeWouldNotParseGetsBareBadRequest(t *testing.T) {
	h := newFullHarness(t)
	query := "?CHANNEL_ID=" + channelID(t, chanPrivate)

	for _, tt := range []struct{ name, line string }{
		{"строчный метод", "get /bitrix/sub/" + query},
		{"метод смешанного регистра", "Get /bitrix/sub/" + query},
		{"метод, которого Node не знает", "FOO /bitrix/sub/" + query},
		{"метод RTSP", "DESCRIBE /bitrix/sub/" + query},
		{"байт вне ASCII в query", "GET /bitrix/sub/" + query + "&x=\xc3\xa9"},
		{"байт вне ASCII в пути", "GET /bitrix/sub/\xa0" + query},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := exchange(t, h.handler, tt.line+" HTTP/1.1\r\nHost: portal.example\r\n\r\n")

			assert.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "%q Node не разобрал бы", tt.line)
			assert.Emptyf(t, got.body, "отказ разборщика без тела")
			assert.Emptyf(t, got.resp.Header.Get("Content-Type"), "отказ разборщика без Content-Type")
			assert.Emptyf(t, got.resp.Header.Get("Access-Control-Allow-Origin"), "отказ разборщика без CORS")
			assert.Truef(t, got.closed(), "после отказа разборщика соединение закрыто")
		})
	}
}

// Метод из списка Node, которого нет в ключе ни одного маршрута, разборщик
// пропускает, а роутер отвечает обычным 404 — как Router.match оригинала.
func TestKnownMethodWithoutRouteGetsNotFound(t *testing.T) {
	h := newFullHarness(t)

	for _, method := range []string{"PURGE", "QUERY", http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			got := exchange(t, h.handler, method+" /bitrix/sub/ HTTP/1.1\r\nHost: portal.example\r\nConnection: close\r\n\r\n")

			assert.Equalf(t, http.StatusNotFound, got.resp.StatusCode, "%s знаком Node и доходит до роутера", method)
			assert.Equalf(t, "*", got.resp.Header.Get("Access-Control-Allow-Origin"), "404 роутера несёт CORS")
		})
	}
}

// Отказ разборщика не молчит (NFR-13): запись в журнале с причиной, повторы
// прореживаются — сканер шлёт такие запросы потоком.
func TestUnparsableRequestIsLogged(t *testing.T) {
	h := newFullHarness(t)

	for range 3 {
		exchange(t, h.handler, "get /bitrix/sub/ HTTP/1.1\r\nHost: portal.example\r\n\r\n")
	}

	rec, found := h.logs.find("запрос отклонён: разборщик Node его не принял бы")
	require.Truef(t, found, "отказ обязан оставлять запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, "get", rec["method"], "запись называет метод: %v", rec)
	assert.Equalf(t, 1, h.logs.count("запрос отклонён: разборщик Node его не принял бы"),
		"повторы прореживаются, лог: %v", h.logs.all())
}
