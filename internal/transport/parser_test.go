package transport

import (
	"bufio"
	"errors"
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
// разборщик сервера должен увидеть их.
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
	return errors.Is(err, io.EOF)
}

// rawConn — соединение с живым слушателем со сроком в пять секунд.
func rawConn(t *testing.T, h http.Handler) net.Conn {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoErrorf(t, conn.SetDeadline(time.Now().Add(5*time.Second)), "срок соединения ставится")
	return conn
}

// exchange отправляет запрос байтами и читает ответ.
func exchange(t *testing.T, h http.Handler, request string) rawReply {
	t.Helper()
	conn := rawConn(t, h)
	_, err := io.WriteString(conn, request)
	require.NoErrorf(t, err, "запрос уходит")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "ответ на %q читается", request)
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа читается")
	return rawReply{resp: resp, body: string(raw), conn: conn}
}

// Запрос, который разборщик Node не принимает, отвергается до роутера тем же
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

// Отказ разборщика не молчит (NFR-13): запись в журнале с причиной одна на
// окно, потому что сканер шлёт такие запросы потоком (logrepeat); счётчик
// считает каждый отказ с причиной: метод, request-target или CONNECT.
func TestUnparsableRequestIsLoggedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	for _, line := range []string{"get /bitrix/sub/", "FOO /bitrix/sub/", "GET /bitrix/sub/\xa0"} {
		got := exchange(t, h.handler, line+" HTTP/1.1\r\nHost: portal.example\r\n\r\n")
		require.Truef(t, got.closed(), "после отказа разборщика %q соединение закрыто", line)
	}
	conn := rawConn(t, h.handler)
	_, err := io.WriteString(conn, "CONNECT /bitrix/sub/ HTTP/1.1\r\nHost: portal.example\r\n\r\n")
	require.NoErrorf(t, err, "CONNECT уходит")
	_, err = io.ReadAll(conn)
	require.NoErrorf(t, err, "на CONNECT соединение закрывается сервером")

	rec, found := h.logs.find("запрос отклонён: разборщик Node его не принял бы")
	require.Truef(t, found, "отказ обязан оставлять запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, "get", rec["method"], "запись называет метод: %v", rec)
	assert.Equalf(t, 1, h.logs.count("запрос отклонён: разборщик Node его не принял бы"),
		"повторы прореживаются, лог: %v", h.logs.all())
	assert.Equalf(t, []string{UnparsableMethod, UnparsableMethod, UnparsableTarget, UnparsableConnect},
		spy.unparsableReasons(), "каждый отказ разборщика считается метрикой со своей причиной")
}

// CONNECT Node передаёт событию connect, а без его обработчика рвёт
// соединение без ответа, в любой форме request-target (_http_server.js,
// onParserExecuteCommon; сверено с Node 22). net/http отдал бы CONNECT
// роутеру: путь дал бы 404, authority-form — 400 неканонического пути.
func TestConnectIsClosedWithoutAnswer(t *testing.T) {
	h := newFullHarness(t)

	for _, target := range []string{"/bitrix/sub/", "portal.example:443"} {
		t.Run(target, func(t *testing.T) {
			conn := rawConn(t, h.handler)
			_, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: portal.example:443\r\n\r\n")
			require.NoErrorf(t, err, "запрос уходит")

			raw, err := io.ReadAll(conn)
			require.NoErrorf(t, err, "соединение закрывается сервером, а не по сроку чтения")
			assert.Emptyf(t, raw, "на CONNECT сервер не отвечает ничем: %q", raw)
		})
	}
}
