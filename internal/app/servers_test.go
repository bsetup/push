package app

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

// Служебный слушатель стоит перед сетью тем же http.Server, что и [[listener]]:
// без IdleTimeout соединение, оставленное открытым после ответа, держалось бы
// без срока, без MaxHeaderBytes заголовки принимались бы до мегабайта.
// Пределы берутся из тех же ключей [server]; у WriteTimeout своё значение:
// long-polling на служебном слушателе не живёт.
func TestObservabilityServerCarriesServerLimits(t *testing.T) {
	errorLog := log.New(io.Discard, "", 0)
	srv := newObservabilityServer(config.Server{
		ReadHeaderTimeout: config.Duration(7 * time.Second),
		IdleTimeout:       config.Duration(9 * time.Second),
		MaxHeaderBytes:    4096,
	}, errorLog, http.NotFoundHandler())

	assert.Equalf(
		t,
		7*time.Second,
		srv.ReadHeaderTimeout,
		"read_header_timeout обязан действовать и на служебном слушателе",
	)
	assert.Equalf(t, 9*time.Second, srv.IdleTimeout, "idle_timeout обязан действовать и на служебном слушателе")
	assert.Equalf(t, 4096, srv.MaxHeaderBytes, "max_header_bytes обязан действовать и на служебном слушателе")
	assert.Equalf(t, observabilityWriteTimeout, srv.WriteTimeout, "срок записи служебного слушателя — свой")
	assert.Samef(t, errorLog, srv.ErrorLog, "ошибки net/http служебного слушателя обязаны идти в переданный журнал")
}

// Те же пределы — на настоящем процессе: служебный слушатель отвечает 431 на
// заголовки сверх server.max_header_bytes и сам закрывает соединение,
// простоявшее server.idle_timeout после ответа.
func TestRunServiceListenerEnforcesServerLimits(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.IdleTimeout = config.Duration(time.Second)
	cfg.Server.MaxHeaderBytes = 4096

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address := observabilityAddress(t, out)

	// net/http принимает сверх предела ещё запас буфера (headerReadSlop):
	// заголовок в 16 КиБ заведомо за ним.
	rq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+pathHealthz, nil)
	require.NoErrorf(t, err, "запрос обязан собираться")
	rq.Header.Set("X-Padding", strings.Repeat("a", 16<<10))
	resp, err := testClient(t).Do(rq)
	require.NoErrorf(t, err, "служебный слушатель обязан ответить на запрос с большими заголовками")
	require.NoError(t, resp.Body.Close())
	assert.Equalf(t, http.StatusRequestHeaderFieldsTooLarge, resp.StatusCode,
		"заголовки сверх server.max_header_bytes служебный слушатель обязан отвергать")

	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
	require.NoErrorf(t, err, "служебный слушатель обязан принимать соединение")
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "GET "+pathHealthz+" HTTP/1.1\r\nHost: probe\r\n\r\n")
	require.NoErrorf(t, err, "запрос обязан уйти")
	reader := bufio.NewReader(conn)
	answer, err := http.ReadResponse(reader, nil)
	require.NoErrorf(t, err, "служебный слушатель обязан ответить на /healthz")
	_, err = io.Copy(io.Discard, answer.Body)
	require.NoError(t, err)
	require.NoError(t, answer.Body.Close())

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = reader.ReadByte()
	require.ErrorIsf(t, err, io.EOF,
		"соединение, простоявшее server.idle_timeout после ответа, служебный слушатель обязан закрыть сам, получено: %v", err)

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Сканер, бросающий TLS-рукопожатие, даёт net/http запись error на каждое
// соединение; журнал прореживается (logrepeat), счётчик видит каждое
// (NFR-13, NFR-14).
func TestTLSHandshakeFloodIsThinnedButCounted(t *testing.T) {
	certFile, keyFile, _ := selfSignedCert(t)
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS.CertFile = certFile
	cfg.Listeners[0].TLS.KeyFile = keyFile

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address := listenerAddress(t, out)

	const flood = 100
	for range flood {
		// Соединение закрывается до ClientHello: рукопожатие читает EOF.
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
		require.NoErrorf(t, err, "TLS-слушатель обязан принимать TCP-соединение")
		require.NoError(t, conn.Close())
	}

	metrics := observabilityAddress(t, out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeMetrics(t, metrics), `bsetup_push_http_server_errors_total{kind="tls_handshake"} 100`)
	}, 5*time.Second, 20*time.Millisecond,
		"каждое оборванное рукопожатие обязано попасть в счётчик, лог: %q", out.String())

	records := logRecords(t, out.String(), "ошибка HTTP-сервера")
	require.Lenf(t, records, 1, "%d оборванных рукопожатий за окно обязаны дать одну запись", flood)
	assert.Equalf(t, address, records[0]["listener"], "запись обязана называть слушатель")
	message, _ := records[0]["message"].(string)
	assert.Truef(t, strings.HasPrefix(message, "http: TLS handshake error from "),
		"запись обязана нести текст net/http целиком, получено: %q", message)

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Окно прореживания — своё у каждого слушателя и вида записи: поток оборванных
// рукопожатий одного слушателя не прячет ни панику обработчика, ни отказ
// accept, ни запись другого слушателя. Счётчик различает виды меткой kind.
func TestServerErrorLogKeepsWindowPerKindAndListener(t *testing.T) {
	out := &syncBuffer{}
	m := stats.NewMetrics()
	errs := newServerErrors(slog.New(slog.NewJSONHandler(out, nil)), m)
	public, service := errs.errorLog("127.0.0.1:8893"), errs.errorLog("127.0.0.1:9090")

	for i := range 3 {
		public.Printf("http: TLS handshake error from 10.0.0.%d:4000: EOF", i)
		public.Printf("http: panic serving 10.0.0.%d:4000: boom\ngoroutine 1 [running]:", i)
		public.Printf("http: Accept error: accept tcp 127.0.0.1:8893: too many open files; retrying in %dms", 5<<i)
		public.Printf("http: superfluous response.WriteHeader call from main.h (h.go:%d)", i)
		service.Printf("http: TLS handshake error from 10.0.1.%d:4000: EOF", i)
	}

	records := logRecords(t, out.String(), "ошибка HTTP-сервера")
	assert.Lenf(t, records, 5, "по записи на вид и слушатель, лог: %q", out.String())

	body := scrapeHandler(t, m)
	for _, want := range []string{
		`bsetup_push_http_server_errors_total{kind="tls_handshake"} 6`,
		`bsetup_push_http_server_errors_total{kind="panic"} 3`,
		`bsetup_push_http_server_errors_total{kind="accept"} 3`,
		`bsetup_push_http_server_errors_total{kind="other"} 3`,
	} {
		assert.Containsf(t, body, want, "счётчик обязан видеть каждую запись своего вида, получено:\n%s", body)
	}
}

// Вид записи — первые слова текста net/http, без адреса клиента: иначе каждый
// адрес сканера открывал бы своё окно, и прореживание не прореживало бы.
func TestServerErrorHeadDropsClientAddress(t *testing.T) {
	for msg, want := range map[string]string{
		"http: TLS handshake error from 10.0.0.1:4000: EOF":   "http: TLS handshake",
		"http: TLS handshake error from [::1]:4000: EOF":      "http: TLS handshake",
		"http: panic serving 10.0.0.1:4000: boom":             "http: panic serving",
		"http: Accept error: accept tcp: too many open files": "http: Accept error:",
		"http: короткая":                                      "http: короткая",
	} {
		assert.Equalf(t, want, serverErrorHead(msg), "вид записи %q", msg)
	}
}

// Отказ pprof постороннему адресу — запись в журнале (ADR-0015), но не по
// записи на запрос (logrepeat): служебный адрес в образе слушает 0.0.0.0, и
// поток запросов к профилировщику иначе выбирал бы предел journald. Первая
// запись окна проходит, счётчик видит каждый отказ.
func TestPprofDenialFloodIsThinnedButCounted(t *testing.T) {
	out := &syncBuffer{}
	m := stats.NewMetrics()
	h, err := newObservability(config.Observability{PprofEnabled: true, PprofAllow: []string{"10.0.0.0/8"}}, m,
		ports{store: &stubProbe{}, bus: &stubProbe{}, presence: &stubProbe{}}, slog.New(slog.NewJSONHandler(out, nil)))
	require.NoErrorf(t, err, "служебный обработчик обязан собираться")

	const flood = 100
	for i := range flood {
		rq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/heap", nil)
		rq.RemoteAddr = fmt.Sprintf("203.0.113.%d:40000", i)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rq)
		require.Equalf(t, http.StatusForbidden, rec.Code, "посторонний адрес обязан получать 403")
	}

	records := logRecords(t, out.String(), "доступ к pprof запрещён")
	assert.Lenf(t, records, 1, "%d отказов за окно обязаны дать одну запись", flood)
	assert.Containsf(t, scrapeHandler(t, m), `bsetup_push_client_input_rejected_total{reason="pprof_forbidden"} 100`,
		"счётчик обязан видеть каждый отказ pprof")
}
