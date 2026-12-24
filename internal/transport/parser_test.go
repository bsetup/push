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

// net/http-клиент не отправляет строчный метод и не-ASCII байты пути.
type rawReply struct {
	resp *http.Response
	body string
	conn net.Conn
}

// Для незакрытого соединения чтение ждёт до срока, поэтому вызывать лишь при ожидаемом закрытии.
func (r rawReply) closed() bool {
	_, err := r.conn.Read(make([]byte, 1))
	return errors.Is(err, io.EOF)
}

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
