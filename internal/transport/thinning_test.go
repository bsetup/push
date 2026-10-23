package transport

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/protocol/pb"
)

// Записи об отказах на недоверенных путях прореживаются (финальная проверка,
// Ф-В3): один подписанный клиент — а любой пользователь портала владеет
// подписанным каналом своей сессии — иначе за секунду выбирал предел journald
// (RateLimitBurst 10 000 за 30 с), и журнал терял до конца окна все записи
// службы, в том числе настоящие отказы. Журнал получает одну запись на окно по
// арендатору и маршруту, следующая называет пропущенные атрибутом suppressed,
// метрика считает каждое событие.

// clock — часы прореживателя теста: окно сдвигается вручную.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// withClock ставит прореживателю сервера стенда ручные часы.
func withClock(h *harness) *clock {
	c := &clock{now: time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)}
	h.server.repeats = logrepeat.New(logrepeat.DefaultWindow, c.read)
	return c
}

// assertThinned проверяет поток событий: одна запись msg на окно, а первая
// запись следующего окна называет пропущенные — suppressed = events - 1.
func assertThinned(t *testing.T, h *harness, msg string, events int, next func()) {
	t.Helper()
	require.Equalf(t, 1, h.logs.count(msg),
		"%d событий подряд — одна запись %q на окно, лог: %v", events, msg, h.logs.all())
	next()
	require.Eventuallyf(t, func() bool { return h.logs.count(msg) == 2 }, wsWait, time.Millisecond,
		"событие следующего окна обязано пройти в журнал, лог: %v", h.logs.all())
	var suppressed any
	for _, rec := range h.logs.all() {
		if rec["msg"] == msg {
			suppressed = rec["suppressed"]
		}
	}
	assert.EqualValuesf(t, events-1, suppressed,
		"запись следующего окна называет пропущенные в прошлом: %v", h.logs.all())
}

// Текстовые кадры клиента вне binaryMode не обрабатываются (websocket.js:23-26),
// и запись об этом — одна на окно, а не на кадр.
func TestTextFramesOutsideBinaryModeAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy))
	clk := withClock(h.harness)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	const frames = 30
	for range frames {
		wsWrite(t, c, websocket.MessageText, []byte("x"))
	}
	require.Eventuallyf(t, func() bool { return spy.inputRejections(InputTextFrame) == frames }, wsWait, time.Millisecond,
		"метрика обязана считать каждый кадр, получено %d", spy.inputRejections(InputTextFrame))

	assertThinned(t, h.harness, "кадр клиента вне binaryMode не обрабатывается", frames, func() {
		clk.advance(logrepeat.DefaultWindow)
		wsWrite(t, c, websocket.MessageText, []byte("x"))
	})
}

// /rest/ без публичного канала — 4012 до чтения тела. Отказ виден журналу, а
// не только debug-записи кода, но одной записью на окно: маршрут открыт
// наружу (deployment.md §5), и подписи ему не нужно вовсе.
func TestRestWithoutPublicChannelIsThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))
	clk := withClock(h)
	refuse := func() {
		resp := h.do(postProto(t, restTarget(""), incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic)))))
		require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "без публичного канала — 4012")
		require.NoError(t, resp.Body.Close())
	}

	const requests = 20
	for range requests {
		refuse()
	}
	assert.Equalf(t, requests, spy.inputRejections(InputNoPublicChannel), "метрика обязана считать каждый отказ")

	assertThinned(t, h, "публичный канал соединения не определён", requests, func() {
		clk.advance(logrepeat.DefaultWindow)
		refuse()
	})
}

// Неразобранный курсор — подписка без курсора, как у оригинала, и запись
// warn. Значение в запись идёт обрезанным до 256 байт: на кандидате rc.3 один
// запрос с курсором в 921 600 кавычек давал запись в 3,6 МБ — %q и JSON
// удваивали каждую.
func TestUnparsableCursorIsThinnedTruncatedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy), func(o *tuning) { o.PollTimeout = time.Millisecond })
	clk := withClock(h)
	huge := strings.Repeat(`"`, 64<<10)
	poll := func(cursor string) {
		resp := h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid="+cursor))
		require.NoError(t, resp.Body.Close())
	}

	poll(huge)
	const requests = 20
	for range requests - 1 {
		poll("x")
	}
	assert.Equalf(t, requests, spy.inputRejections(InputCursor), "метрика обязана считать каждый курсор")
	rec, ok := h.logs.find("курсор докачки не разобран, запрос обслуживается как подписка без курсора")
	require.Truef(t, ok, "неразобранный курсор обязан оставить запись, лог: %v", h.logs.all())
	cursor, _ := rec["cursor"].(string)
	assert.LessOrEqualf(t, len(cursor), maxLoggedPath, "значение курсора в записи обрезано до %d байт", maxLoggedPath)
	assert.EqualValuesf(t, len(huge), rec["length"], "запись называет длину значения целиком")
	assert.NotContainsf(t, fmt.Sprint(rec), strings.Repeat(`"`, maxLoggedPath+1),
		"значение целиком в запись не попадает")

	assertThinned(t, h, "курсор докачки не разобран, запрос обслуживается как подписка без курсора", requests, func() {
		clk.advance(logrepeat.DefaultWindow)
		poll("x")
	})
}

// У WebSocket тот же курсор прореживается той же записью: маршрут подписки
// один, транспорта два.
func TestUnparsableWebSocketCursorIsThinnedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy))
	withClock(h.harness)

	const dials = 5
	for range dials {
		c := h.mustDial(t, wsTarget(t, chanPrivate, "mid=x"))
		h.awaitSubscribed(t, 1)
		_ = c.CloseNow()
	}
	assert.Equalf(t, dials, spy.inputRejections(InputCursor), "метрика обязана считать каждый курсор")
	assert.Equalf(t, 1, h.logs.count("курсор докачки не разобран, запрос обслуживается как подписка без курсора"),
		"%d апгрейдов с неразобранным курсором — одна запись на окно, лог: %v", dials, h.logs.all())
}

// Смешанный батч — публикация и channelStats, — исполнение которого
// отказало, отвечает 500, но в журнал отказ пишет ядро, прореженно по
// арендатору; обработчик повторяет его только на debug. До финальной
// проверки каждый такой запрос давал запись error «запрос не обслужен» сверх
// записи ядра — на маршруте /rest/, открытом наружу.
func TestMixedBatchExecutionFailureIsNotLoggedTwice(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Store = &brokenStore{Store: memory.NewStore(memory.StoreOptions{})}
		o.Core = newCore(o)
	})
	mixed := &pb.RequestBatch{Requests: []*pb.Request{
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))},
		}}},
		{Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{
			Channels: []*pb.ChannelId{{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}},
		}}},
	}}

	const requests = 5
	for range requests {
		resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), mixed))
		require.Equalf(t, http.StatusInternalServerError, resp.StatusCode, "неисполненный смешанный батч — 500")
		require.NoError(t, resp.Body.Close())
	}

	assert.Equalf(t, 1, h.logs.count("публикация потеряна: mid не выдан"),
		"%d потерь подряд — одна запись ядра на окно, лог: %v", requests, h.logs.all())
	for _, rec := range h.logs.all() {
		if rec["msg"] == "запрос не обслужен" {
			assert.NotEqualf(t, "ERROR", rec["level"],
				"отказ исполнения обработчик не дублирует уровнем error: %v", rec)
		}
	}
}
