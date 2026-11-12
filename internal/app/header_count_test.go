package app

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Заголовки запроса к [[listener]] ограничены только байтами —
// server.max_header_bytes (с запасом буфера net/http до 4 КиБ), как и до Go
// 1.27. С Go 1.27 net/http по умолчанию отвергает 431 запрос больше чем с 500
// строками заголовков (http.DefaultMaxHeaderValueCount), даже если он
// укладывается в байты, а Node такой запрос принимал: «всё, что принимал Node,
// принимается» (docs/compatibility.md §1.2; СК-603). Число строк не должно
// отвергать запрос, который проходит по байтам, — а сверх байтов по-прежнему 431.
func TestListenerRefusesHeadersByBytesNotByLineCount(t *testing.T) {
	tests := []struct {
		name     string
		maxBytes int
		lines    int
		padding  int
		want     int
	}{
		{name: "501 строка в 64 КиБ", maxBytes: 64 << 10, lines: 500, want: http.StatusNoContent},
		{name: "2000 строк в 64 КиБ", maxBytes: 64 << 10, lines: 1999, want: http.StatusNoContent},
		{name: "строки по 4 байта до предела 64 КиБ", maxBytes: 64 << 10, lines: 16000, want: http.StatusNoContent},
		{name: "строки в запасе буфера сверх предела 1 КиБ", maxBytes: 1 << 10, lines: 1100, want: http.StatusNoContent},
		{
			name: "заголовок сверх предела 64 КиБ", maxBytes: 64 << 10, padding: 72 << 10,
			want: http.StatusRequestHeaderFieldsTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			address := serveListener(t, tt.maxBytes)
			var head strings.Builder
			// Host — первая строка, остальные — короче некуда: «a:».
			head.WriteString("GET /healthz HTTP/1.1\r\nHost: probe\r\n")
			for range tt.lines {
				head.WriteString("a:\r\n")
			}
			if tt.padding > 0 {
				head.WriteString("X-Padding: " + strings.Repeat("a", tt.padding) + "\r\n")
			}
			head.WriteString("\r\n")

			got := statusOf(t, address, head.String())

			assert.Equalf(t, tt.want, got,
				"запрос с %d строками заголовков (%d байт) при max_header_bytes = %d: ответ %d, ожидался %d",
				tt.lines+1, head.Len(), tt.maxBytes, got, tt.want)
		})
	}
}

// serveListener поднимает http.Server клиентского слушателя — тот же, что
// собирает Run для [[listener]], — на свободном порту и отвечает 204 на любой
// запрос.
func serveListener(t *testing.T, maxHeaderBytes int) string {
	t.Helper()
	srv := newServer(context.Background(), config.Server{
		ReadHeaderTimeout: config.Duration(5 * time.Second),
		IdleTimeout:       config.Duration(5 * time.Second),
		MaxHeaderBytes:    maxHeaderBytes,
	}, log.New(io.Discard, "", 0), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "свободный порт обязан находиться")
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	t.Cleanup(func() {
		require.NoErrorf(t, srv.Close(), "слушатель обязан закрываться")
		require.ErrorIsf(t, <-served, http.ErrServerClosed, "слушатель обязан завершиться закрытием")
	})
	return ln.Addr().String()
}

// statusOf отправляет запрос как есть и возвращает код ответа.
func statusOf(t *testing.T, address, request string) int {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
	require.NoErrorf(t, err, "слушатель обязан принимать соединение")
	defer func() { _ = conn.Close() }()
	require.NoErrorf(t, conn.SetDeadline(time.Now().Add(5*time.Second)), "срок соединения обязан ставиться")
	_, err = io.WriteString(conn, request)
	require.NoErrorf(t, err, "запрос обязан уйти")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "слушатель обязан ответить")
	require.NoErrorf(t, resp.Body.Close(), "тело ответа обязано закрываться")
	return resp.StatusCode
}
