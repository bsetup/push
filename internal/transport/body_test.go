package transport

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Тело запроса — ресурс клиента: читается в срок, а там, где ответ ясен до
// него, не читается вовсе (шаг 23).

// Тело, которое клиент присылает по байту или не присылает вовсе, не держит
// обработчик без срока (П3-07): по истечении server.read_body_timeout ответ —
// 408 и закрытие соединения. До шага 23 срока не было: заголовки пришли, а
// тело обработчик ждал вечно.
func TestStalledBodyIsCutByReadDeadline(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.ReadBodyTimeout = 200 * time.Millisecond })
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoErrorf(t, err, "соединение со слушателем")
	t.Cleanup(func() { _ = c.Close() })
	_, err = fmt.Fprintf(
		c,
		"POST /bitrix/pub/?CHANNEL_ID=%s HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n0123456789",
		chanPrivate,
	)
	require.NoErrorf(t, err, "заголовки и начало тела уходят")

	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	require.NoErrorf(t, err, "сервер обязан ответить, не дождавшись тела, в срок чтения тела")
	defer func() { _ = resp.Body.Close() }()
	assert.Equalf(t, http.StatusRequestTimeout, resp.StatusCode, "недочитанное в срок тело — 408")
	assert.Truef(t, resp.Close, "соединение с недочитанным телом закрывается (Connection: close)")
	_, found := h.logs.find("тело запроса не дочитано в отведённый срок")
	assert.Truef(t, found, "отказ оставляет запись в журнале, лог: %v", h.logs.all())
}

// 413 за тело сверх max_payload — одни и те же байты заголовков, объявлена
// длина или нет: Connection: close стоит в заголовках ответа сервера, а не
// дописывается net/http после Content-Length. Go 1.27 перестал класть его в
// заголовки сам при переполнении MaxBytesReader, и у тела без объявленной
// длины порядок строк разошёлся с go1.26 и с отказом по Content-Length (СК-605).
func TestBodyOverLimitAnswers413WithSameHeaderLines(t *testing.T) {
	const limit = 64
	body := strings.Repeat("x", limit+1)
	want := []string{
		"HTTP/1.1 413 Request Entity Too Large",
		"Access-Control-Allow-Origin: *",
		"Connection: close",
		"Content-Type: text/plain",
		"Content-Length: 0",
	}
	for name, framing := range map[string]string{
		"объявленная длина": fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body),
		"chunked":           fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body),
	} {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = limit })
			srv := httptest.NewServer(h.handler)
			t.Cleanup(srv.Close)
			c, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoErrorf(t, err, "соединение со слушателем")
			t.Cleanup(func() { _ = c.Close() })
			require.NoErrorf(t, c.SetDeadline(time.Now().Add(5*time.Second)), "срок соединения обязан ставиться")

			_, err = fmt.Fprintf(c, "POST /bitrix/pub/?CHANNEL_ID=%s HTTP/1.1\r\nHost: x\r\n%s", chanPrivate, framing)
			require.NoErrorf(t, err, "запрос уходит")

			var got []string
			reader := bufio.NewReader(c)
			for {
				line, err := reader.ReadString('\n')
				require.NoErrorf(t, err, "заголовки ответа обязаны прийти целиком, прочитано: %q", got)
				line = strings.TrimRight(line, "\r\n")
				if line == "" {
					break
				}
				if !strings.HasPrefix(line, "Date: ") {
					got = append(got, line)
				}
			}
			assert.Equalf(t, want, got, "строки заголовков 413 (%s) — те же, что у go1.26 и у отказа по Content-Length", name)
		})
	}
}

// slowStore фиксирует партию не раньше, чем через delay.
type slowStore struct {
	push.Store
	delay time.Duration
}

func (s slowStore) Commit(ctx context.Context, tenantID string, drafts []push.Draft) ([]protocol.MessageID, error) {
	time.Sleep(s.delay)
	return s.Store.Commit(ctx, tenantID, drafts)
}

// Срок чтения тела снимается, как только тело прочитано: иначе он сработал бы
// посреди ожидания ответа — здесь батча с публикацией и channelStats, чей ответ
// ждёт исполнения публикации, — net/http принял бы срок за уход клиента,
// отменил бы контекст запроса, и ответ не ушёл бы вовсе.
func TestReadDeadlineIsClearedAfterBody(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.ReadBodyTimeout = 100 * time.Millisecond
		o.Store = slowStore{Store: memory.NewStore(memory.StoreOptions{}), delay: 400 * time.Millisecond}
	})
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)
	batch := incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic)))
	batch.Requests = append(batch.Requests,
		statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}).GetRequests()...)
	raw, err := protocol.EncodeFrame(batch)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+restTarget(channelPair(t, chanPrivate, chanPublic)), bytes.NewReader(raw))
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoErrorf(t, err, "ответ обязан прийти и после срока чтения тела: тело прочитано вовремя")
	defer func() { _ = resp.Body.Close() }()
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "ответ команды отдаётся")
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotEmptyf(t, data, "кадр ответа channelStats обязан уйти, а не потеряться с отменённым контекстом")
}

// countingBody считает чтения тела.
type countingBody struct {
	io.Reader
	reads atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.Reader.Read(p)
}

func (b *countingBody) Close() error { return nil }

// /rest/ без публичного канала соединения отвечает 4012, не читая тела (П3-11,
// V3): ответ ясен из query, а тело недоверенного клиента — до max_payload
// байт, которые иначе читались бы и держались в памяти ради отказа.
func TestRestRefusesWithoutPublicChannelBeforeReadingBody(t *testing.T) {
	h := newFullHarness(t)
	body := &countingBody{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		"/bitrix/rest/?CHANNEL_ID="+channelID(t, chanPrivate), body)
	r.RemoteAddr = "203.0.113.7:51000"

	resp := h.do(r)

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "без публичного канала — 4012")
	assert.Equalf(
		t,
		protocol.CodePublicChannelIDRequired.StatusText(),
		bodyText(t, resp),
		"тело отказа — по таблице кодов",
	)
	assert.Zerof(t, body.reads.Load(), "тело недоверенного клиента не читается, когда отказ ясен до него")
}

func bodyText(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(data)
}

// Тело, которого обработчик не читает, — отказ, ясный до тела, или запрос
// мимо маршрутов, — net/http дочитывает до ответа сам (до 256 КиБ), и срок
// чтения тела действует и на это дочитывание. До исправления срока у него не
// было: клиент, объявивший тело и не приславший его, не получал ответа вовсе,
// а соединение и его горутина жили, пока клиент не уйдёт, — мимо
// read_body_timeout и до срока остановки процесса.
func TestUnreadBodyDoesNotHoldResponse(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.ReadBodyTimeout = 200 * time.Millisecond })
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	// Апгрейд, отвергнутый обвязкой до 101, отвечает обычным статусом HTTP, и
	// его тело net/http дочитывает так же.
	upgrade := "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
	cases := []struct {
		name    string
		line    string
		headers string
		status  int
	}{
		{
			"4012 без публичного канала",
			"POST /bitrix/rest/?CHANNEL_ID=" + channelID(t, chanPrivate),
			"",
			http.StatusBadRequest,
		},
		{"мимо маршрутов", "POST /nowhere/", "", http.StatusNotFound},
		{"неканонический путь", "POST /bitrix/pub/../rest/", "", http.StatusBadRequest},
		{"признак протокола v5", "GET /bitrix/sub/?jsonRpc=true", "", http.StatusBadRequest},
		{"апгрейд, отвергнутый до 101", "GET " + wsTarget(t, chanPrivate, "jsonRpc=true"), upgrade, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoErrorf(t, err, "соединение со слушателем")
			t.Cleanup(func() { _ = c.Close() })
			_, err = fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: x\r\n%sContent-Length: 100\r\n\r\n0123456789", tc.line, tc.headers)
			require.NoErrorf(t, err, "заголовки и начало тела уходят")

			require.NoError(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			require.NoErrorf(t, err, "%s: ответ обязан уйти в срок чтения тела, а не ждать недосланного тела", tc.line)
			defer func() { _ = resp.Body.Close() }()
			assert.Equalf(t, tc.status, resp.StatusCode, "%s: код ответа — тот же, что без тела", tc.line)
			assert.Truef(t, resp.Close, "%s: соединение с недочитанным телом закрывается", tc.line)
		})
	}
}

// Срок тела, поставленный апгрейду с телом, в WebSocket-сессию не переходит:
// перехват соединения (Hijack) снимает сроки сокета, и сессия живёт дольше
// read_body_timeout. Ping клиента идут, пока срок тела не истечёт трижды, и
// каждый получает pong.
func TestUpgradeWithDeclaredBodyOutlivesBodyDeadline(t *testing.T) {
	const timeout = 100 * time.Millisecond
	h := newWSHarness(t, func(o *tuning) { o.ReadBodyTimeout = timeout })
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoErrorf(t, conn.SetDeadline(time.Now().Add(10*time.Second)), "срок соединения ставится")
	_, err = io.WriteString(conn,
		handshakeWith(wsTarget(t, chanPrivate), "Sec-WebSocket-Version: 13", "Content-Length: 10")+"0123456789")
	require.NoErrorf(t, err, "рукопожатие уходит")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoErrorf(t, err, "ответ на рукопожатие читается")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд с телом проходит")
	c := &rawWS{conn: conn, br: br}

	for until := time.Now().Add(3 * timeout); time.Now().Before(until); {
		c.roundTrip(t)
	}
}
