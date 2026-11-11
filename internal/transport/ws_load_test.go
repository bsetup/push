//go:build load

// Нагрузочный сценарий WebSocket (NFR-23). Вынесен за тег сборки: он держит
// десятки тысяч соединений и в обычный прогон `make test` не входит.
//
//	make test/load                                  — 10 000 соединений, TCP
//	BSPUSH_LOAD_CONNS=100000 BSPUSH_LOAD_TRANSPORT=pipe make test/load
//
// Транспорт выбирается переменной BSPUSH_LOAD_TRANSPORT:
//
//   - tcp (умолчание) — настоящие сокеты петли; честнее всего, но упирается в
//     kern.maxfilesperproc: клиент и сервер живут в одном процессе, и каждое
//     соединение стоит двух дескрипторов;
//   - pipe — соединения в памяти процесса (net.Pipe). Дескрипторов не тратит
//     вовсе и позволяет измерить цену самой сессии — горутины, буферы
//     библиотеки, запись в реестре — там, где предел дескрипторов ниже
//     измеряемого числа соединений.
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

// loadPing — период ping в сценарии. Боевые 120 секунд здесь не годятся:
// облегчённый клиент сценария на ping не отвечает, и на прогоне длиннее двух
// периодов сервер начал бы законно рвать соединения (FR-16). Сам heartbeat
// проверяется отдельными случаями в handler_ws_test.go.
const loadPing = time.Hour

// connsPerListener — сколько соединений вешается на один слушатель. Предел
// эфемерных портов считается на четвёрку «адрес и порт источника, адрес и порт
// назначения», поэтому на один порт назначения их приходится не больше размера
// диапазона (на darwin — 16384).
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

	// Цена соединения — куча и стеки его горутин: HeapAlloc один не видит
	// стеков (три горутины на соединение) и того, что куча держит у ОС про
	// запас, — аудит намерил 47 КиБ RSS против 19 КиБ кучи (П7-01).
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

	// Утверждение о линейности в проверяемой форме: цена соединения ограничена
	// константой, а не растёт с их числом (NFR-23).
	assert.Lessf(t, perConn, uint64(128*1024),
		"на соединение обязано уходить не больше 128 КиБ кучи, вышло %s", mib(perConn))
	assert.Lessf(t, heapInuse+stacks, uint64(128*1024),
		"на соединение обязано уходить не больше 128 КиБ кучи и стеков вместе, вышло %s", mib(heapInuse+stacks))
}

func mib(bytes uint64) string {
	if bytes < 1<<20 {
		return fmt.Sprintf("%.1f КиБ", float64(bytes)/1024)
	}
	return fmt.Sprintf("%.1f МиБ", float64(bytes)/(1<<20))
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

// newLoadDialer поднимает слушатели и возвращает функцию, открывающую очередное
// соединение с уже пройденным апгрейдом.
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
		// Срок щедрый: на сотнях тысяч соединений accept и разбор идут с задержкой,
		// и ложный обрыв рукопожатия испортил бы измерение, а не защитил сервер.
		ReadHeaderTimeout: time.Minute,
		ErrorLog:          slog.NewLogLogger(discardLogger().Handler(), slog.LevelError),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// loadTarget — путь апгрейда i-го соединения. Каждому свой канал: так реестр
// нагружается всеми 256 шардами, а число каналов совпадает с числом соединений
// и годится в проверяемое утверждение.
//
// Нумерация идёт с единицы: идентификатор из одних нулей — это нулевое значение
// channel.ID, и реестр читает его как «приватной части нет» (hub.Add). На
// настоящих идентификаторах, порождаемых как md5, такого значения не бывает.
func loadTarget(t *testing.T, i int) string {
	t.Helper()
	id := fmt.Sprintf("%032x", i+1)
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte(id))
	return "/bitrix/subws/?CHANNEL_ID=" + id + "." + hex.EncodeToString(mac.Sum(nil))
}

// rawUpgrade проходит рукопожатие вручную. Клиент библиотеки здесь не годится:
// он держит на соединение пару буферов bufio и собственный http.Transport, и на
// сотне тысяч соединений измерялась бы цена клиента, а не сервера.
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

// pipeListener раздаёт соединения в памяти процесса: дескрипторов они не
// тратят, и предел kern.maxfilesperproc перестаёт быть потолком сценария.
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

// dial отдаёт клиентский конец очередного соединения. Вызов блокируется до
// Accept: net.Pipe не буферизует, и раздавать концы впрок бессмысленно.
func (l *pipeListener) dial() net.Conn {
	server, client := net.Pipe()
	l.conns <- server
	return client
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
