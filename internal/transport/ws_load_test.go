//go:build load

// TCP расходует два дескриптора на соединение; pipe их не расходует.
package transport

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Нагрузочный клиент не отвечает на ping, поэтому период увеличен.
const loadPing = time.Hour

// Число соединений на слушатель ограничено диапазоном исходящих портов.
const connsPerListener = 8000

func TestWebSocketHoldsManyConnections(t *testing.T) {
	total := envInt(t, "BSPUSH_LOAD_CONNS", 10000)
	transport := os.Getenv("BSPUSH_LOAD_TRANSPORT")
	if transport == "" {
		transport = "tcp"
	}

	h := newFullHarness(t, func(o *tuning) {
		o.Logger = discardLogger()
		o.PingInterval = loadPing
	})

	dial := newLoadDialer(t, h.handler, transport, listenerCount(total))

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	goroutinesBefore := runtime.NumGoroutine()

	start := time.Now()
	conns := make([]net.Conn, 0, total)
	for i := range total {
		c, err := dial(i)
		require.NoErrorf(t, err, "соединение %d из %d не поднялось", i+1, total)
		conns = append(conns, c)
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	elapsed := time.Since(start)

	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == total },
		2*time.Minute, 20*time.Millisecond,
		"все %d соединений обязаны зарегистрироваться в реестре, зарегистрировано %d",
		total, h.core.Hub().Channels())

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// HeapAlloc не учитывает стеки и резерв кучи.
	perConn := (after.HeapAlloc - before.HeapAlloc) / uint64(total)
	heapInuse := (after.HeapInuse - before.HeapInuse) / uint64(total)
	stacks := (after.StackInuse - before.StackInuse) / uint64(total)
	t.Logf("соединений %d, транспорт %s, поднято за %s (%.0f/с)", total, transport, elapsed.Round(time.Millisecond),
		float64(total)/elapsed.Seconds())
	t.Logf("куча: %s → %s, на соединение %s (HeapInuse %s); стеки на соединение %s",
		mib(before.HeapAlloc), mib(after.HeapAlloc), mib(perConn), mib(heapInuse), mib(stacks))
	t.Logf("память процесса у ОС: %s, пиковый RSS %s (%s на соединение); горутин: %d → %d (%.1f на соединение)",
		mib(after.Sys), mib(peakRSS(t)), mib(peakRSS(t)/uint64(total)), goroutinesBefore, runtime.NumGoroutine(),
		float64(runtime.NumGoroutine()-goroutinesBefore)/float64(total))

	assert.Lessf(t, perConn, uint64(128*1024),
		"на соединение обязано уходить не больше 128 КиБ кучи, вышло %s", mib(perConn))
	assert.Lessf(t, heapInuse+stacks, uint64(128*1024),
		"на соединение обязано уходить не больше 128 КиБ кучи и стеков вместе, вышло %s", mib(heapInuse+stacks))
}

func mib(size uint64) string {
	if size < 1<<20 {
		return fmt.Sprintf("%.1f КиБ", float64(size)/1024)
	}
	return fmt.Sprintf("%.1f МиБ", float64(size)/(1<<20))
}

func envInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	require.NoErrorf(t, err, "%s обязана быть числом", name)
	return value
}

func listenerCount(total int) int {
	return max(1, (total+connsPerListener-1)/connsPerListener)
}

func newLoadDialer(t *testing.T, handler http.Handler, transport string, listeners int) func(int) (net.Conn, error) {
	t.Helper()

	switch transport {
	case "pipe":
		ln := newPipeListener()
		serveLoad(t, handler, ln)
		return func(i int) (net.Conn, error) {
			c := ln.dial()
			return c, rawUpgrade(t, c, "load", loadTarget(t, i))
		}

	case "tcp":
		addrs := make([]string, 0, listeners)
		for range listeners {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoErrorf(t, err, "слушатель сценария обязан подниматься")
			serveLoad(t, handler, ln)
			addrs = append(addrs, ln.Addr().String())
		}
		return func(i int) (net.Conn, error) {
			addr := addrs[i%len(addrs)]
			c, err := net.Dial("tcp", addr)
			if err != nil {
				return nil, err
			}
			return c, rawUpgrade(t, c, addr, loadTarget(t, i))
		}

	default:
		t.Fatalf("неизвестный транспорт сценария %q: ожидались tcp или pipe", transport)
		return nil
	}
}

func serveLoad(t *testing.T, handler http.Handler, ln net.Listener) {
	t.Helper()
	srv := &http.Server{
		Handler: handler,
		// При большой нагрузке accept и разбор заголовков могут задерживаться.
		ReadHeaderTimeout: time.Minute,
		ErrorLog:          slog.NewLogLogger(discardLogger().Handler(), slog.LevelError),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// Разные каналы распределяют нагрузку по шардам реестра.
// Нулевой channel.ID означает отсутствие приватной части.
func loadTarget(t *testing.T, i int) string {
	t.Helper()
	id := fmt.Sprintf("%032x", i+1)
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte(id))
	return "/bitrix/subws/?CHANNEL_ID=" + id + "." + hex.EncodeToString(mac.Sum(nil))
}

// Ручной апгрейд исключает из замера буферы и транспорт клиента библиотеки.
func rawUpgrade(t *testing.T, c net.Conn, host, target string) error {
	t.Helper()
	request := "GET " + target + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: AQIDBAUGBwgJCgsMDQ4PEC==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(c, request); err != nil {
		return fmt.Errorf("запрос апгрейда: %w", err)
	}

	var (
		head = make([]byte, 0, 256)
		buf  = make([]byte, 256)
	)
	for !bytes.Contains(head, []byte("\r\n\r\n")) {
		n, err := c.Read(buf)
		if err != nil {
			return fmt.Errorf("ответ апгрейда: %w", err)
		}
		head = append(head, buf[:n]...)
	}
	if !bytes.HasPrefix(head, []byte("HTTP/1.1 101")) {
		return fmt.Errorf("апгрейд не состоялся: %q", firstLine(head))
	}
	return nil
}

func firstLine(b []byte) string {
	if i := bytes.IndexByte(b, '\r'); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial() net.Conn {
	server, client := net.Pipe()
	l.conns <- server
	return client
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
