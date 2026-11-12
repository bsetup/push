package transport

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Предел одновременных соединений подписки (ADR-0056): limits.max_connections
// мест на процесс и limits.max_connections_per_addr — на адрес клиента. Место
// держит подписка любого транспорта всё время, пока работает её обработчик;
// сверх предела — 4029 → HTTP 429, у WebSocket до апгрейда, тем же ответом,
// что у ограничителя частоты.

const slotRefusedMsg = "соединение подписки отклонено: заняты все места предела соединений"

// withSlots задаёт пределы мест процесса и адреса; ноль — без предела.
func withSlots(process, addr int) func(*tuning) {
	return func(o *tuning) {
		o.MaxConnections = process
		o.MaxConnectionsPerAddr = addr
	}
}

// longPoll — опрос, который не кончится таймаутом сам за время случая:
// место он отдаёт только уходом клиента.
func longPoll(o *tuning) { o.PollTimeout = time.Minute }

// fromAddr — тот же запрос с адреса клиента addr: IPv4 или IPv6 — пиру
// IPv6 net/http пишет адрес в квадратных скобках.
func fromAddr(r *http.Request, addr string) *http.Request {
	r.RemoteAddr = net.JoinHostPort(addr, "5555")
	return r
}

// xff — заголовок доверенного прокси, называющий адрес клиента.
func xff(addr string) http.Header {
	h := http.Header{}
	h.Set("X-Forwarded-For", addr)
	return h
}

// park паркует long-poll на приватном канале hexChannel с адреса addr и ждёт,
// пока подписка встанет в реестр: место к этому моменту уже занято. Канал у
// каждого опроса случая свой — по числу каналов реестра видно, что опрос встал.
// Возвращённая функция уводит клиента.
func park(t *testing.T, h *harness, hexChannel, addr string) context.CancelFunc {
	t.Helper()
	ctx, leave := context.WithCancel(t.Context())
	t.Cleanup(leave)
	before := h.core.Hub().Channels()
	r := fromAddr(get(t, subscribeTarget(t, hexChannel)), addr).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.do(r).Body.Close()
	}()
	t.Cleanup(func() { <-done })
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > before }, wsWait, time.Millisecond,
		"опрос с %s на канал %s обязан встать в реестр", addr, hexChannel)
	return leave
}

// admitted отвечает, получил ли запрос место: подписка на неразбираемый
// CHANNEL_ID отвечает 4010 сразу после допуска, а без места — 4029.
func admitted(t *testing.T, h *harness, addr string) bool {
	t.Helper()
	resp := h.do(fromAddr(get(t, "/bitrix/sub/?CHANNEL_ID=broken"), addr))
	status := resp.StatusCode
	require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")
	require.Containsf(t, []int{http.StatusBadRequest, http.StatusTooManyRequests}, status,
		"подписка на неразбираемый канал — 4010 или, без места, 4029; получено %d", status)
	return status == http.StatusBadRequest
}

// refusedPoll прогоняет опрос, которому места быть не должно. Срок — на
// случай, когда место всё же нашлось: опрос тогда паркуется на минуту, и
// тест упал бы через неё, а не сразу.
func refusedPoll(t *testing.T, h *harness, r *http.Request) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(r.Context(), wsWait)
	defer cancel()
	return h.do(r.WithContext(ctx))
}

// assertSlotRefused — ответ на подписку без места: 4029 → HTTP 429 и тело
// кода дословно, как у ограничителя частоты (FR-25, ADR-0018).
func assertSlotRefused(t *testing.T, resp *http.Response) {
	t.Helper()
	require.NotNilf(t, resp, "отказ в месте обязан прийти обычным ответом HTTP")
	assert.Equalf(t, http.StatusTooManyRequests, resp.StatusCode, "отказ в месте — 4029 → HTTP 429")
	assert.Equalf(t, "4029: Too many connections", body(t, resp),
		"тело отказа — «<код>: <текст>» дословно, тот же ответ, что у ограничителя частоты")
}

// Опрос сверх предела процесса получает 4029 и в реестр не встаёт, а запись в
// журнале и метрика называют предел — эксплуатанту видно, какой из двух
// упёрся.
func TestLongPollBeyondProcessLimitIsRefused(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withSlots(2, 0), withMetrics(spy), longPoll)
	park(t, h, chanPrivate, "203.0.113.7")
	park(t, h, chanOther, "198.51.100.9")

	resp := refusedPoll(t, h, fromAddr(get(t, subscribeTarget(t, chanPublic)), "192.0.2.44"))

	assertSlotRefused(t, resp)
	assert.Equalf(t, 2, h.core.Hub().Channels(), "отвергнутая подписка в реестр не встаёт")
	assert.Equalf(t, []string{LimitProcess}, spy.connectionRefusals(), "метрика считает отказ с пределом процесса")
	rec, ok := h.logs.find(slotRefusedMsg)
	require.Truef(t, ok, "отказ обязан оставить запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, LimitProcess, rec["limit"], "запись называет предел")
	assert.EqualValuesf(t, 2, rec["max"], "запись называет величину предела")
	assert.Equalf(t, TransportPolling, rec["transport"], "запись называет транспорт")
	assert.Equalf(t, "192.0.2.44", rec["client"], "запись называет адрес клиента")
}

// Предел адреса отказывает только своему адресу: соседний адрес получает
// место, пока у процесса оно есть.
func TestLongPollBeyondAddrLimitIsRefusedOnlyForThatAddr(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withSlots(0, 1), withMetrics(spy), longPoll)
	park(t, h, chanPrivate, "203.0.113.7")

	resp := refusedPoll(t, h, fromAddr(get(t, subscribeTarget(t, chanOther)), "203.0.113.7"))

	assertSlotRefused(t, resp)
	assert.Equalf(t, []string{LimitAddr}, spy.connectionRefusals(), "метрика считает отказ с пределом адреса")
	park(t, h, chanOther, "198.51.100.9")
}

// WebSocket сверх предела отвергается до апгрейда, обычным ответом HTTP — как
// ограничитель частоты, 4001 и отказ арендатора: клиент не видит события
// open, и pull.js не обнуляет счётчик попыток, отступая растущей паузой.
// Место одно на оба транспорта, а соединение, занявшее его, отказ соседа не
// задевает.
func TestWebSocketBeyondProcessLimitIsRefusedBeforeUpgrade(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withSlots(1, 0), withMetrics(spy))
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	refused, resp, err := h.dial(t, wsTarget(t, chanOther), nil)

	require.Errorf(t, err, "апгрейд сверх предела не должен состояться")
	require.Nilf(t, refused, "соединение сверх предела не устанавливается вовсе")
	assertSlotRefused(t, resp)
	assert.Equalf(t, 1, h.core.Hub().Channels(), "отвергнутая подписка в реестр не встаёт")
	assert.Equalf(t, []string{LimitProcess}, spy.connectionRefusals(), "метрика считает отказ с пределом процесса")
	rec, ok := h.logs.find(slotRefusedMsg)
	require.Truef(t, ok, "отказ обязан оставить запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, TransportWebSocket, rec["transport"], "запись называет транспорт")

	assertSlotRefused(t, refusedPoll(t, h.harness, get(t, subscribeTarget(t, chanOther))))

	h.publish(t, chanPrivate, `{"n":1}`, 3600)
	_, frame, err := read(t, c)
	require.NoErrorf(t, err, "соединение, занявшее место, обязано получать сообщения")
	assert.Containsf(t, string(frame), `{"n":1}`, "до соединения дошло опубликованное сообщение")
}

// Адрес WebSocket-клиента — тот же, что у ограничителя частоты: за доверенным
// прокси — из X-Forwarded-For (clientKey).
func TestWebSocketBeyondAddrLimitIsRefusedOnlyForThatAddr(t *testing.T) {
	h := newWSHarness(t, withSlots(0, 1), func(o *tuning) { o.TrustedProxies = []string{"127.0.0.0/8"} })
	_, resp, err := h.dial(t, wsTarget(t, chanPrivate), xff("203.0.113.7"))
	require.NoErrorf(t, err, "первое соединение адреса обязано пройти")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	h.awaitSubscribed(t, 1)

	_, resp, err = h.dial(t, wsTarget(t, chanOther), xff("203.0.113.7"))

	require.Errorf(t, err, "второе соединение того же адреса сверх предела не проходит")
	assertSlotRefused(t, resp)
	_, resp, err = h.dial(t, wsTarget(t, chanOther), xff("198.51.100.9"))
	require.NoErrorf(t, err, "соединение другого адреса обязано пройти")
	assert.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд другого адреса отвечает 101")
}

// Без ключей предела нет вовсе (умолчание, ADR-0056): соединения одного адреса
// не отвергаются, и учёт не заводит ни счётчика, ни записей адресов.
func TestDisabledConnectionLimitsRefuseNothing(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy), longPoll)

	for range 5 {
		h.mustDial(t, wsTarget(t, chanPrivate))
	}
	for i := range 5 {
		park(t, h.harness, fmt.Sprintf("%032x", 0xd0+i), "203.0.113.7")
	}

	assert.Emptyf(t, spy.connectionRefusals(), "выключенный предел не отказывает никому")
	assert.Zerof(t, h.server.slots.process.Load(), "выключенный предел процесса мест не считает")
	assert.Zerof(t, h.server.slots.addrs(), "выключенный предел адреса записей не заводит")
}

// Место освобождает возврат обработчика, каким бы путём соединение ни ушло:
// утечка на любом пути оставила бы процесс без мест, и следующий шаг ответил
// бы 4029 (NFR-26 для мест).
func TestConnectionSlotIsReleasedWhenConnectionEnds(t *testing.T) {
	gate := newWriteGate()
	h := newWSHarnessOn(t, gate, withSlots(1, 1), func(o *tuning) {
		o.BufferBytes = 600 // два сообщения по 259 байт: третье переполняет
		o.PollTimeout = 50 * time.Millisecond
	})
	freed := func(path string) {
		t.Helper()
		require.Eventuallyf(t, func() bool { return h.server.slots.process.Load() == 0 && h.server.slots.addrs() == 0 },
			wsWait, time.Millisecond, "место обязано освободиться: %s", path)
	}

	c := h.mustDial(t, wsTarget(t, chanOther))
	h.awaitSubscribed(t, 1)
	_ = c.Close(websocket.StatusNormalClosure, "")
	freed("WebSocket закрыт клиентом")

	c = h.mustDial(t, wsTarget(t, chanOther))
	h.awaitSubscribed(t, 1)
	_ = c.CloseNow()
	freed("WebSocket оборван клиентом")

	c = h.mustDial(t, "/bitrix/subws/?CHANNEL_ID=broken")
	expectClose(t, c, protocol.CodeWrongChannelID)
	freed("отказ подписки после апгрейда")

	c = h.mustDial(t, wsTarget(t, chanOther))
	h.awaitSubscribed(t, 1)
	gate.block()
	for range 3 {
		h.publishFast(t, chanOther, `"y"`)
	}
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 0 }, wsWait, time.Millisecond,
		"переполненное соединение обязано уйти из реестра")
	gate.release()
	_ = c.CloseNow()
	freed("переполнение буфера писателя")

	require.Equalf(t, http.StatusNotModified, status(t, h.do(get(t, subscribeTarget(t, chanOther)))),
		"опрос без сообщений отвечает по таймауту")
	freed("таймаут опроса")

	done := h.subscriber(t, chanOther)
	h.publishFast(t, chanOther, `"z"`)
	require.Equalf(t, http.StatusOK, status(t, <-done), "опрос отвечает пришедшим сообщением")
	freed("ответ опроса с данными")

	leave := park(t, h.harness, chanOther, "203.0.113.7")
	leave()
	freed("уход клиента опроса")

	assert.Truef(t, admitted(t, h.harness, "203.0.113.7"), "после всех путей место свободно")
	freed("отказ подписки опроса")
}

// Остановка процесса снимает WebSocket кодом 1001 и отпускает опрос — места
// обоих свободны, как только обработчики вернулись.
func TestConnectionSlotIsReleasedOnShutdown(t *testing.T) {
	h := newWSHarness(t, withSlots(2, 0), longPoll)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)
	poll, stopPoll := context.WithCancelCause(t.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTarget(t, chanOther)).WithContext(poll)) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 2 }, wsWait, time.Millisecond,
		"опрос обязан встать в реестр рядом с WebSocket")
	require.EqualValuesf(t, 2, h.server.slots.process.Load(), "оба соединения держат по месту")

	h.stop()
	stopPoll(ErrShutdown)

	_, _, err := read(t, c)
	require.Errorf(t, err, "остановка закрывает WebSocket")
	require.Equalf(
		t,
		http.StatusNotModified,
		status(t, <-done),
		"опрос, застигнутый остановкой, отвечает со своим курсором",
	)
	require.Eventuallyf(t, func() bool { return h.server.slots.process.Load() == 0 }, wsWait, time.Millisecond,
		"места остановленных соединений обязаны освободиться, занято: %d", h.server.slots.process.Load())
	assert.Truef(t, admitted(t, h.harness, "203.0.113.7"), "после остановки соединений место свободно")
}

// panickingStore — хранилище, падающее в чтении истории: паника драйвера
// уходит из обработчика к net/http (push.Core.catchUp).
type panickingStore struct{ push.Store }

func (panickingStore) Since(context.Context, string, []channel.Ref, protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	panic("драйвер упал в чтении истории")
}

// Паника обработчика место не уносит: его освобождает отложенный вызов.
func TestConnectionSlotIsReleasedWhenHandlerPanics(t *testing.T) {
	h := newFullHarness(t, withSlots(1, 1), func(o *tuning) {
		o.Store = panickingStore{Store: memory.NewStore(memory.StoreOptions{
			MessageTTL: o.Limits.MessageTTL.Duration(), ChannelTTL: o.Limits.ChannelTTL.Duration(),
		})}
	})
	cursor := h.publish(t, chanPrivate, `"x"`, 3600)

	recovered := func() (r any) {
		defer func() { r = recover() }()
		h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+cursor.String())))
		return nil
	}()

	require.NotNilf(t, recovered, "паника драйвера обязана дойти из обработчика до net/http")
	assert.Zerof(t, h.server.slots.process.Load(), "место процесса упавшего обработчика свободно")
	assert.Zerof(t, h.server.slots.addrs(), "место адреса упавшего обработчика свободно")
	assert.Truef(t, admitted(t, h, "203.0.113.7"), "следующая подписка того же адреса получает место")
}

// Карта адресов помнит только адреса с живыми соединениями: запись уходит с
// последним местом адреса, и поток разных адресов память не копит.
func TestAddressSlotsForgetAddressesWithoutConnections(t *testing.T) {
	h := newFullHarness(t, withSlots(0, 1), longPoll)
	leave := park(t, h, chanPrivate, "203.0.113.7")
	require.Equalf(t, 1, h.server.slots.addrs(), "адрес припаркованного опроса — в карте")

	const addrs = 500
	for i := range addrs {
		require.Truef(t, admitted(t, h, fmt.Sprintf("198.51.%d.%d", i/250, i%250+1)), "адрес %d получает место", i)
	}
	assert.Equalf(t, 1, h.server.slots.addrs(), "после %d адресов в карте только адрес живого соединения", addrs)

	leave()
	require.Eventuallyf(t, func() bool { return h.server.slots.addrs() == 0 }, wsWait, time.Millisecond,
		"последнее место адреса уносит его запись, в карте: %d", h.server.slots.addrs())
}

// Поток отказов одного предела — одна запись на окно, а метрика считает
// каждый (NFR-13, NFR-14): клиент, переподключающийся по кругу, иначе выбирал
// бы предел journald.
func TestConnectionRefusalsAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withSlots(1, 0), withMetrics(spy), longPoll)
	clk := withClock(h)
	park(t, h, chanPrivate, "203.0.113.7")

	const refusals = 30
	for range refusals {
		require.Falsef(t, admitted(t, h, "198.51.100.9"), "подписка сверх предела отвергается")
	}
	require.Lenf(t, spy.connectionRefusals(), refusals, "метрика обязана считать каждый отказ")

	assertThinned(t, h, slotRefusedMsg, refusals, func() {
		clk.advance(logrepeat.DefaultWindow)
		require.Falsef(t, admitted(t, h, "198.51.100.9"), "подписка сверх предела отвергается и в новом окне")
	})
}

// Параллельный допуск не превышает ни одного предела: место процесса берётся
// сравнением с обменом, место адреса — под блокировкой его шарда. Пока никто
// не освобождает мест, допущенных ровно столько, сколько мест есть, — не
// больше и не меньше; освобождённые места возвращают учёт к нулю.
func TestParallelAdmissionNeverExceedsLimits(t *testing.T) {
	cases := []struct {
		name          string
		process, addr int
		want          int
	}{
		{"предел процесса", 10, 0, 10},
		{"предел адреса", 0, 3, 8 * 3},
		{"оба предела", 10, 3, 10},
	}
	const addrs, perAddr = 8, 16
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSlots(c.process, c.addr)
			start := make(chan struct{})
			var (
				wg     sync.WaitGroup
				mu     sync.Mutex
				held   []slot
				byAddr [addrs]atomic.Int64
			)
			for i := range addrs * perAddr {
				wg.Go(func() {
					<-start
					sl, refused := s.acquire(fmt.Sprintf("203.0.113.%d", i%addrs))
					if refused != nil {
						return
					}
					byAddr[i%addrs].Add(1)
					mu.Lock()
					held = append(held, sl)
					mu.Unlock()
				})
			}
			close(start)
			wg.Wait()

			assert.Lenf(t, held, c.want, "допущено %d из %d попыток при пределах процесса %d и адреса %d",
				len(held), addrs*perAddr, c.process, c.addr)
			for a := range byAddr {
				if c.addr > 0 {
					assert.LessOrEqualf(t, byAddr[a].Load(), int64(c.addr), "адрес %d получил мест сверх предела", a)
				}
			}
			for _, sl := range held {
				sl.release()
			}
			assert.Zerof(t, s.process.Load(), "освобождённые места возвращают счётчик процесса к нулю")
			assert.Zerof(t, s.addrs(), "освобождённые места уносят записи адресов")
		})
	}
}
