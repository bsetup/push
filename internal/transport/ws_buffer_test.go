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

func withBuffer(bytes int64) func(*tuning) {
	return func(o *tuning) { o.BufferBytes = bytes }
}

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

func TestWindowFlushesEarlyAtHalfBuffer(t *testing.T) {
	h := newWSHarness(t, withBuffer(64<<10))
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	c.SetReadLimit(1 << 20)
	h.awaitSubscribed(t, 1)

	// Всплеск меньше буфера, чтобы задержка записи не вызвала переполнение.
	body := `"` + strings.Repeat("x", 1000) + `"`
	h.publishFast(t, chanPrivate, `"первое"`)
	const burst = 38
	for range burst {
		h.publishFast(t, chanPrivate, body)
	}

	// Отмена чтения закрывает соединение, поэтому срок общий для всех кадров.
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

func TestOverflowAbortsWriteInProgress(t *testing.T) {
	gate := newWriteGate()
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

// Невалидный UTF-8 доходит до писателя из хранилища или чужой шины.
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

func TestUnparsableCursorIsLogged(t *testing.T) {
	h := newFullHarness(t)
	resp := h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid=not-a-cursor"))
	require.NoError(t, resp.Body.Close())

	_, found := h.logs.find("курсор докачки не разобран, запрос обслуживается как подписка без курсора")
	assert.Truef(t, found, "неразобранный курсор обязан оставить запись, лог: %v", h.logs.all())
}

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
