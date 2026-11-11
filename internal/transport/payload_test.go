package transport

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingListener считает, сколько байт сервер прочитал из соединения к
// моменту, когда начал отвечать. Так видно, дочитал ли он тело, — со стороны
// клиента это различимо только обрывом записи, а он зависит от размеров
// буферов ядра.
type countingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []*countingConn
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	cc := &countingConn{Conn: c}
	cc.atFirstWrite.Store(-1)
	l.mu.Lock()
	l.conns = append(l.conns, cc)
	l.mu.Unlock()
	return cc, nil
}

// readBeforeAnswer — сколько байт сервер прочитал до первого байта ответа на
// единственном соединении слушателя.
func (l *countingListener) readBeforeAnswer(t *testing.T) int64 {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.Lenf(t, l.conns, 1, "случаю нужно ровно одно соединение")
	return l.conns[0].atFirstWrite.Load()
}

type countingConn struct {
	net.Conn
	read         atomic.Int64
	atFirstWrite atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.atFirstWrite.CompareAndSwap(-1, c.read.Load())
	return c.Conn.Write(p)
}

// postOversized отправляет запрос с объявленной длиной тела limit+extra и
// самим телом, как это делает urllib стенда, и читает ответ. Тело пишется
// своей горутиной: сервер, не читающий тела, иначе остановил бы запись
// теста, а не свою.
func postOversized(
	t *testing.T,
	h http.Handler,
	target string,
	limit, extra int,
) (*http.Response, *countingListener, int) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	cl := &countingListener{Listener: srv.Listener}
	srv.Listener = cl
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoErrorf(t, conn.SetDeadline(time.Now().Add(10*time.Second)), "срок соединения ставится")

	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: portal.example\r\nContent-Length: %d\r\n\r\n", target, limit+extra)
	go func() {
		_, _ = io.WriteString(conn, head+strings.Repeat("x", limit+extra))
	}()

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "ответ на тело сверх предела читается")
	return resp, cl, len(head)
}

// Тело сверх max_payload отвергается 413 не раньше, чем прочитан limit+1 байт
// тела, — как у оригинала, который копит тело до превышения предела и лишь
// тогда отвечает и рвёт соединение (routing.js:302-318). Ответ по одной
// объявленной длине клиент, пишущий тело целиком до чтения ответа, получал
// обрывом записи вместо 413 (аудит П2-05, вектор smoke.py №8). Читать больше
// limit+1 байт незачем: решение уже принято, а тело в гигабайт не должно
// стоить гигабайта чтения.
func TestOversizedBodyIsReadUpToLimitBeforeRefusal(t *testing.T) {
	const limit = 64 << 10
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = limit })

	for _, tt := range []struct{ route, target string }{
		{"pub", publishTarget(chanPrivate)},
		{"rest", restTarget(channelPair(t, chanPrivate, chanPublic))},
	} {
		t.Run(tt.route, func(t *testing.T) {
			resp, cl, head := postOversized(t, h.handler, tt.target, limit, 10<<10)

			assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "тело сверх предела — 413")
			assert.Truef(t, resp.Close, "после 413 соединение закрывается: хвост тела не дочитан")
			read := cl.readBeforeAnswer(t)
			assert.GreaterOrEqualf(t, read, int64(head+limit+1),
				"до ответа сервер обязан прочитать limit+1 байт тела, прочитано %d байт запроса при заголовке в %d", read, head)
			assert.Lessf(t, read, int64(head+limit+10<<10),
				"дочитывать тело целиком сервер не обязан: прочитано %d байт", read)
		})
	}
}

// Объявленная длина сверх предела решает раньше 4012 у /rest/ — как у
// оригинала, где тело копится раньше разбора (ADR-0045, п. 3): соединение без
// публичного канала получает тот же 413 после тех же limit+1 байт.
func TestDeclaredOversizeOutranksMissingPublicChannel(t *testing.T) {
	const limit = 64 << 10
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = limit })

	resp, cl, head := postOversized(t, h.handler, restTarget(channelID(t, chanPrivate)), limit, 10)

	assert.Equalf(
		t,
		http.StatusRequestEntityTooLarge,
		resp.StatusCode,
		"объявленная длина сверх предела — 413 раньше 4012",
	)
	assert.GreaterOrEqualf(t, cl.readBeforeAnswer(t), int64(head+limit+1), "413 — после limit+1 байт тела")
}

// Тело ровно в предел принимается: граница — «больше max_payload», а не «не
// меньше» (FR-20, routing.js:306).
func TestBodyOfExactlyLimitIsAccepted(t *testing.T) {
	const limit = 1024
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = limit })
	payload := `{"n":"` + strings.Repeat("x", limit-8) + `"}`
	require.Lenf(t, payload, limit, "тело теста — ровно предел")

	resp := h.do(post(t, publishTarget(chanPrivate), payload))

	assert.Equalf(t, http.StatusOK, status(t, resp), "тело ровно в max_payload принимается")
}
