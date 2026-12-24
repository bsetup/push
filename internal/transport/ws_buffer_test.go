package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Память и кадры писателя WebSocket (ADR-0043): окно коалесцирования
// ограничено, переполнение обрывает запись сразу, накопленное в окне не
// теряется на остановке и при вытеснении, отказы пишутся по уровням.

// withBuffer задаёт предел буфера писателя в байтах.
func withBuffer(bytes int64) func(*tuning) {
	return func(o *tuning) { o.BufferBytes = bytes }
}

// readFrames читает кадры до срока и отдаёт их тексты.
func readFrames(t *testing.T, c *websocket.Conn, within time.Duration) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	var frames []string
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return frames
		}
		frames = append(frames, string(data))
	}
}

// Накопленное в окне defaultBatchWindow уходит кадром раньше конца окна,
// дойдя до половины буфера писателя (ADR-0043). Всплеск больше половины
// буфера: часть кадров приходит раньше середины окна, ни один кадр не больше
// половины буфера и одного сообщения, и все сообщения доходят. Без предела
// окно копило бы кадр размером со всё, что пришло за окно, на каждого
// подписчика.
func TestWindowFlushesEarlyAtHalfBuffer(t *testing.T) {
	h := newWSHarness(t, withBuffer(64<<10))
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	c.SetReadLimit(1 << 20)
	h.awaitSubscribed(t, 1)

	// Всплеск больше половины буфера и меньше буфера целиком: соединение он
	// не переполняет, как бы медленно ни шла запись.
	body := `"` + strings.Repeat("x", 1000) + `"`
	h.publishFast(t, chanPrivate, `"первое"`) // открывает окно
	const burst = 38
	for range burst {
		h.publishFast(t, chanPrivate, body)
	}

	// Кадры читаются с отметкой времени. Чтение одно, со сроком больше окна:
	// отмена чтения закрывает соединение у библиотеки.
	type frame struct {
		at   time.Duration
		text string
	}
	var frames []frame
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 2*defaultBatchWindow)
	defer cancel()
	total := 0
	for total < burst+1 {
		_, data, err := c.Read(ctx)
		require.NoErrorf(t, err, "кадр обязан прийти: получено сообщений %d из %d", total, burst+1)
		frames = append(frames, frame{at: time.Since(start), text: string(data)})
		total += strings.Count(string(data), protocol.LegacyBegin)
	}
	early := 0
	for _, f := range frames[1:] {
		assert.LessOrEqualf(
			t,
			len(f.text),
			32<<10+1500,
			"кадр окна не больше половины буфера и одного сообщения: %d байт",
			len(f.text),
		)
		if f.at < defaultBatchWindow/2 {
			early++
		}
	}
	assert.Positivef(t, early, "накопленное обязано уходить раньше конца окна, дойдя до половины буфера: кадры %v", frames)
	assert.Equalf(t, burst+1, total, "все сообщения всплеска доходят, ни одно не теряется")
}

// Переполнение буфера обрывает и запись, начатую до него: клиент видит обрыв
// сразу, а не по сроку записи WSWriteTimeout (здесь десять секунд). Иначе
// кадр в записи держал бы память до этого срока, хотя соединение уже снято с
// учёта (ADR-0043, п. 3).
func TestOverflowAbortsWriteInProgress(t *testing.T) {
	gate := newWriteGate()
	// Предел — тысяча байт: первое сообщение держит буфер, пока стоит его
	// запись, следующие по 259 байт копятся в очереди, и третье из них
	// переполняет буфер.
	h := newWSHarnessOn(t, gate, withBuffer(1000), func(o *tuning) { o.WSWriteTimeout = 10 * time.Second })
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	gate.block()
	h.publishFast(t, chanPrivate, `"писатель встанет на записи этого"`)
	require.Eventuallyf(t, func() bool { return gate.stuck() > 0 }, wsWait, time.Millisecond,
		"писатель обязан встать на записи первого сообщения")
	for i := range 5 {
		h.publishFast(t, chanPrivate, fmt.Sprintf(`"%d"`, i))
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	require.Errorf(t, err, "переполнение обязано оборвать соединение")
	assert.NotErrorIsf(t, err, context.DeadlineExceeded,
		"обрыв обязан прийти сразу по переполнению, а не по сроку записи в десять секунд: %v", err)
}

// Остановка отдаёт накопленное в окне до кадра закрытия 1001 (ADR-0043):
// эфемерное сообщение (expiry = 0) докачкой не вернуть.
func TestShutdownFlushesWindowBeforeGoingAway(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	h.publishFast(t, chanPrivate, `"открывает окно"`)
	h.publishFast(t, chanPrivate, `"в окне"`)
	h.stop()

	frames := readFrames(t, c, wsWait)
	assert.Containsf(t, strings.Join(frames, ""), `"в окне"`,
		"накопленное в окне обязано уйти до закрытия, кадры: %q", frames)
}

// Вытеснение лимитом max_conn_per_channel отдаёт накопленное в окне до кадра
// закрытия 4029 (ADR-0043): старая связь заменена новой, но принятое ею
// сообщение уходит.
func TestEvictionFlushesWindowBeforeClose(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) { o.Limits.MaxConnPerChannel = 1 })
	pair := channelPair(t, chanPrivate, chanPublic)
	old := h.mustDial(t, subscribeTargetWS(pair))
	h.awaitSubscribed(t, 1)

	h.publishFast(t, chanPrivate, `"открывает окно"`)
	h.publishFast(t, chanPrivate, `"в окне"`)
	h.mustDial(t, subscribeTargetWS(pair))

	frames := readFrames(t, old, wsWait)
	assert.Containsf(t, strings.Join(frames, ""), `"в окне"`,
		"накопленное в окне обязано уйти до 4029, кадры: %q", frames)
}

// Тело, не разбираемое как JSON, даёт одно предупреждение при публикации,
// сколько бы подписчиков его ни получило (FR-23, ADR-0043): запись несёт
// request_id публикующего запроса, а кодировщик тело не разбирает.
func TestNonJSONBodyIsWarnedOnceAtPublication(t *testing.T) {
	h := newWSHarness(t)
	const subscribers = 3
	conns := make([]*websocket.Conn, 0, subscribers)
	for range subscribers {
		conns = append(conns, h.mustDial(t, wsTarget(t, chanPrivate)))
	}
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 && len(conns) == subscribers },
		wsWait, time.Millisecond, "подписки обязаны встать в реестр")
	h.awaitSubscribed(t, 1)

	resp := h.do(
		postProto(t, binaryPublishTarget(), incomingBatch(outgoing(`не json`, 0, privateReceiver(t, chanPrivate)))),
	)
	require.NoError(t, resp.Body.Close())
	for i, c := range conns {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "подписчик %d обязан получить сообщение", i)
		require.Containsf(t, string(data), `"text":не json}`, "тело доставляется как есть")
	}

	warnings := 0
	for _, rec := range h.logs.all() {
		if strings.Contains(fmt.Sprint(rec["msg"]), "не разбирается как JSON") {
			warnings++
			assert.NotEmptyf(t, rec["request_id"], "предупреждение пишется при публикации, с request_id: %v", rec)
		}
	}
	assert.Equalf(t, 1, warnings, "одна публикация — одно предупреждение, а не по одному на %d подписчиков", subscribers)
}

// Кадр клиента сверх max_payload: библиотека закрывает соединение кодом 1009,
// сервер пишет warn и считает отказ метрикой (NFR-13).
func TestOversizedClientFrameIsLoggedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy), func(o *tuning) { o.Limits.MaxPayload = 1024 })
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	require.NoErrorf(t, c.Write(t.Context(), websocket.MessageBinary, make([]byte, 4096)), "кадр уходит клиентом")
	_, _, err := read(t, c)
	assert.Equalf(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err), "сервер закрывает кодом 1009: %v", err)

	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("кадр клиента больше предела: соединение закрыто кодом 1009")
		return ok
	}, wsWait, time.Millisecond, "отказ обязан оставить запись warn, лог: %v", h.logs.all())
	assert.Containsf(t, spy.websocketFailures(), wsOpTooBig, "отказ обязан считаться метрикой")
}

// Уход клиента (peerGone) отказом закрытия не считается, иначе счётчик в
// closeFrame шумел бы от каждого закрытого браузера. Отказ — истёкший срок
// (timedOut). Неизвестная ошибка на клиента не списывается.
func TestCloseFailureClassification(t *testing.T) {
	gone := []error{
		net.ErrClosed, io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE,
		fmt.Errorf("обёртка: %w", net.ErrClosed),
		websocket.CloseError{Code: websocket.StatusNormalClosure},
	}
	for _, err := range gone {
		assert.Truef(t, peerGone(err), "%v — клиент ушёл сам, это не отказ", err)
		assert.Falsef(t, timedOut(err), "%v — не истечение срока", err)
	}
	expired := []error{
		os.ErrDeadlineExceeded,
		context.DeadlineExceeded,
		fmt.Errorf("i/o: %w", os.ErrDeadlineExceeded),
	}
	for _, err := range expired {
		assert.Truef(t, timedOut(err), "%v — клиент не ответил в срок", err)
		assert.Falsef(t, peerGone(err), "%v — клиент не уходил", err)
	}
	assert.Falsef(t, peerGone(errors.New("что-то иное")), "неизвестный отказ не списывается на клиента")
}

// Восстановление шины закрывает WebSocket кодом 1012 «служба перезапущена»
// (ADR-0044), а накопленное в окне не отдаёт (см. hub.ReasonResync): клиент
// переподключается со своим курсором и докачивает пропущенное.
func TestWebSocketClosesWithServiceRestartOnBusResync(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	h.publishFast(t, chanPrivate, `"открывает окно"`)
	_, _, err := read(t, c)
	require.NoErrorf(t, err, "первое сообщение уходит сразу")
	h.publishFast(t, chanPrivate, `"в окне"`)
	require.Equalf(t, 1, h.core.Hub().Resync(), "соединение стенда обязано сняться")

	_, data, err := read(t, c)
	assert.Equalf(t, websocket.StatusServiceRestart, websocket.CloseStatus(err),
		"после восстановления шины соединение закрывается кодом 1012, не отдавая накопленного (%q): %v", data, err)
}

// Восстановление шины отвечает припаркованному опросу как по таймауту: 304 с
// курсором, который передал клиент. Следующий опрос с ним докачивает
// пропущенное за разрыв (ADR-0044).
func TestLongPollAnswersWithCursorOnBusResync(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.PollTimeout = time.Minute })
	h.publish(t, chanPrivate, `{"n":1}`, 60)
	second := h.publish(t, chanPrivate, `{"n":2}`, 60)

	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid="+second.String())) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться")

	h.core.Hub().Resync()

	select {
	case resp := <-done:
		defer func() { _ = resp.Body.Close() }()
		assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "опрос отвечает как по таймауту")
		assert.Equalf(t, second.String(), resp.Header.Get("Last-Message-Id"),
			"курсор — переданный клиентом: следующий опрос докачает всё после него")
	case <-time.After(wsWait):
		t.Fatal("опрос обязан ответить сразу после восстановления шины")
	}
}

// Кадр, который не кодируется, закрывает соединение кодом 1000, считается
// в bsetup_push_websocket_errors_total{op="encode"} и пишется записью error
// (NFR-13). Повод — тело с неправильным UTF-8: строку protobuf с ним не
// закодировать, а до писателя такое тело доходит только из хранилища или с
// чужой шины.
func TestFrameEncodingFailureIsLoggedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy))
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	id := protocol.MessageID{}
	h.core.Hub().Broadcast("default", []channel.Ref{{Private: mustID(t, chanPrivate)}},
		&pb.OutgoingMessage{Id: id.Bytes(), Body: "\xff\xfe"})

	_, _, err := read(t, c)
	assert.Equalf(
		t,
		websocket.StatusNormalClosure,
		websocket.CloseStatus(err),
		"отказ кодирования закрывает кодом 1000: %v",
		err,
	)
	require.Eventuallyf(t, func() bool {
		for _, op := range spy.websocketFailures() {
			if op == wsOpEncode {
				return true
			}
		}
		return false
	}, wsWait, time.Millisecond, "отказ кодирования обязан считаться")
	_, found := h.logs.find("запрос не обслужен")
	assert.Truef(t, found, "отказ кодирования обязан оставить запись error, лог: %v", h.logs.all())
}

// Курсор mid, не прошедший грамматику, обслуживается как подписка без
// курсора, как у оригинала (site/content/docs/compatibility/requests.md §2.1), и оставляет запись
// warn (NFR-13).
func TestUnparsableCursorIsLogged(t *testing.T) {
	h := newFullHarness(t)
	resp := h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid=not-a-cursor"))
	require.NoError(t, resp.Body.Close())

	_, found := h.logs.find("курсор докачки не разобран, запрос обслуживается как подписка без курсора")
	assert.Truef(t, found, "неразобранный курсор обязан оставить запись, лог: %v", h.logs.all())
}

// Накопленное в окне отдаётся на остановке в срок closeGrace, а не в срок
// записи WSWriteTimeout (здесь десять секунд): клиент, переставший читать,
// не затягивает остановку до срока записи (ADR-0043).
func TestShutdownFlushIsBoundedByCloseGrace(t *testing.T) {
	gate := newWriteGate()
	h := newWSHarnessOn(t, gate, func(o *tuning) { o.WSWriteTimeout = 10 * time.Second })
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	h.publishFast(t, chanPrivate, `"открывает окно"`)
	_, _, err := read(t, c)
	require.NoErrorf(t, err, "первое сообщение уходит сразу")
	h.publishFast(t, chanPrivate, `"в окне"`)
	gate.block()

	start := time.Now()
	h.stop()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, _, err = c.Read(ctx)
	require.Errorf(t, err, "соединение обязано закрыться")
	assert.Lessf(t, time.Since(start), 3*time.Second,
		"отдача накопленного на остановке ограничена сроком закрытия, а не записи в десять секунд: %v", err)
}
