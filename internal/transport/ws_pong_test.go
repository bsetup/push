package transport

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
)

// Коды управляющих кадров (RFC 6455 §5.5).
const (
	opClose = 0x8
	opPing  = 0x9
	opPong  = 0xA
)

// rawWS — WebSocket-клиент на голом сокете. Клиентская библиотека шлёт pong
// только в ответ на ping, а RFC 6455 §5.5.3 разрешает клиенту и незапрошенный
// pong — его этот клиент и шлёт.
type rawWS struct {
	conn net.Conn
	br   *bufio.Reader

	// mu держит кадр клиента целиком: пишут тест и ответчик на ping.
	mu sync.Mutex
}

// dialRaw проходит рукопожатие на слушателе стенда и отдаёт клиента после
// ответа 101.
func dialRaw(t *testing.T, h *wsHarness, target string) *rawWS {
	t.Helper()
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoErrorf(t, conn.SetDeadline(time.Now().Add(10*time.Second)), "срок соединения ставится")

	_, err = io.WriteString(conn, handshakeWith(target, "Sec-WebSocket-Version: 13"))
	require.NoErrorf(t, err, "рукопожатие уходит")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoErrorf(t, err, "ответ на рукопожатие читается")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд на %s обязан проходить", target)
	return &rawWS{conn: conn, br: br}
}

// send пишет кадр клиента: FIN и маска (RFC 6455 §5.3). Нагрузка управляющего
// кадра — не больше 125 байт.
func (c *rawWS) send(op byte, payload []byte) error {
	mask := [4]byte{0x5a, 0xa5, 0x3c, 0xc3}
	frame := append([]byte{0x80 | op, 0x80 | byte(len(payload))}, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%len(mask)])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.conn.Write(frame)
	return err
}

// next читает кадр сервера: без маски, длина — семь бит, 16 или 64.
func (c *rawWS) next() (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(c.br, head[:]); err != nil {
		return 0, nil, err
	}
	n := uint64(head[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, n)
	_, err := io.ReadFull(c.br, payload)
	return head[0] & 0x0f, payload, err
}

// roundTrip шлёт ping клиента и ждёт парного pong. Кадры клиента сервер читает
// по порядку, поэтому к ответу всё отправленное раньше прочитано, и колбэк pong
// по каждому уже отработал.
func (c *rawWS) roundTrip(t *testing.T) {
	t.Helper()
	const mark = "sync"
	require.NoErrorf(t, c.send(opPing, []byte(mark)), "ping клиента уходит")
	for {
		op, payload, err := c.next()
		require.NoErrorf(t, err, "ответ на ping клиента обязан прийти")
		if op == opPong && string(payload) == mark {
			return
		}
	}
}

// answerPings отвечает на ping сервера в фоне, как ответил бы user agent, и
// считает ответы. Горутина кончается с соединением, и тест её дожидается.
func (c *rawWS) answerPings(t *testing.T) *atomic.Int64 {
	t.Helper()
	answered := new(atomic.Int64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			op, payload, err := c.next()
			if err != nil {
				return
			}
			if op != opPing {
				continue
			}
			if c.send(opPong, payload) != nil {
				return
			}
			answered.Add(1)
		}
	}()
	t.Cleanup(func() {
		_ = c.conn.Close()
		<-done
	})
	return answered
}

// newCountingPresence — шпион Touch поверх memory-присутствия на умолчаниях.
func newCountingPresence() *countingPresence {
	return &countingPresence{Presence: memory.NewPresence(memory.PresenceOptions{
		OnlineTTL: testLimits().OnlineTTL.Duration(), OnlineDelta: testLimits().OnlineDelta.Duration(),
	})}
}

// awaitSubscriptionTouch ждёт меток, которые ставит сама подписка: дальше
// каждое продление — от pong.
func awaitSubscriptionTouch(t *testing.T, presence *countingPresence) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return len(presence.calls()) == 1 }, wsWait, time.Millisecond,
		"подписка обязана поставить метки присутствия один раз")
}

// Незапрошенный pong продлевает метки присутствия не чаще раза в тридцать
// секунд — четверть периода ping и заметно меньше срока жизни метки в 130
// секунд (ADR-0055).
func TestUnsolicitedPongRenewalIsThirtySeconds(t *testing.T) {
	assert.Equalf(t, 30*time.Second, defaultPongRenewal,
		"срок продления меток незапрошенным pong — 30 секунд (ADR-0055)")
}

// Поток незапрошенных pong продлевает метки присутствия не чаще срока
// (находка СК-21, ADR-0055): кадр в шесть байт иначе стоил записи по всем
// каналам соединения в общий Presence, и клиент с одной подписью гнал бы её со
// скоростью ответа Redis или СУБД. Подписка метки уже поставила, и тысяча pong
// подряд продлевает их не больше одного раза; остальные считает метрика.
func TestUnsolicitedPongFloodRenewsPresenceAtMostOnce(t *testing.T) {
	presence := newCountingPresence()
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy), func(o *tuning) { o.Presence = presence })
	c := dialRaw(t, h, wsTarget(t, chanPrivate))
	awaitSubscriptionTouch(t, presence)

	const pongs = 1000
	for i := range pongs {
		require.NoErrorf(t, c.send(opPong, []byte("сам")), "незапрошенный pong %d уходит", i+1)
	}
	c.roundTrip(t)

	renewed := len(presence.calls()) - 1
	assert.LessOrEqualf(t, renewed, 1,
		"%d незапрошенных pong продлили метки %d раз, а не больше раза в %s", pongs, renewed, defaultPongRenewal)
	assert.Equalf(t, pongs, renewed+spy.pongsSkipped(),
		"каждый pong, не продливший метки, обязан считаться метрикой")
}

// Ping сервера продлевает метки, что бы клиент ни слал между ping: первый pong
// после ping продлевает их вне срока (ADR-0055). Иначе незапрошенный pong,
// продливший метку незадолго до ping, отнимал бы продление у штатного цикла, и
// метка живого клиента истекала бы до следующего ping — она живёт всего на
// десять секунд дольше его периода.
func TestServerPingRenewsPresenceAmidPongFlood(t *testing.T) {
	presence := newCountingPresence()
	h := newWSHarness(t, func(o *tuning) {
		o.Presence = presence
		o.PingInterval = 50 * time.Millisecond
	})
	c := dialRaw(t, h, wsTarget(t, chanPrivate))
	pings := c.answerPings(t)
	awaitSubscriptionTouch(t, presence)

	// Незапрошенный pong — на каждом опросе. Срок продления (30 секунд) за тест
	// не истекает ни разу, и продлить метки может только ping сервера.
	require.Eventuallyf(t, func() bool {
		_ = c.send(opPong, []byte("сам"))
		return pings.Load() >= 3 && len(presence.calls()) >= 4
	}, wsWait, time.Millisecond, "каждый ping сервера обязан продлевать метки и среди незапрошенных pong")
}

// Незапрошенный pong продлевает метки снова, когда срок продления прошёл, и не
// чаще: между продлениями — не меньше срока (ADR-0055). Срок сокращён швом
// сервера, боевые тридцать секунд проверяет утверждение о константе.
func TestUnsolicitedPongRenewsPresenceOncePerRenewalPeriod(t *testing.T) {
	const renewal = 100 * time.Millisecond
	presence := newCountingPresence()
	h := newWSHarness(t, func(o *tuning) { o.Presence = presence })
	h.server.pongRenewal = renewal
	c := dialRaw(t, h, wsTarget(t, chanPrivate))
	awaitSubscriptionTouch(t, presence)

	start := time.Now()
	require.Eventuallyf(t, func() bool {
		_ = c.send(opPong, []byte("сам"))
		return len(presence.calls()) >= 4
	}, wsWait, time.Millisecond, "незапрошенный pong обязан продлевать метки снова, когда срок продления прошёл")
	c.roundTrip(t)
	elapsed := time.Since(start)

	renewed := len(presence.calls()) - 1
	assert.LessOrEqualf(t, renewed, int(elapsed/renewal)+1,
		"за %s незапрошенные pong продлили метки %d раз — чаще раза в %s", elapsed, renewed, renewal)
}

// Записи, между которыми встаёт readerHold.
const (
	msgReadStopped = "чтение соединения прекращено"
	msgPongMissing = "pong не пришёл к следующему ping: соединение обрывается"
)

// readerHold задерживает читателя на записи о конце чтения — до записи об
// отсутствии pong или, если её нет, на срок hold. Сессия отменяется, когда
// читатель вернулся, и задержка открывает окно, в котором горутина ping уже
// видит закрытое соединение, а отмены сессии ещё нет. Без задержки это окно —
// микросекунды, и гонка ловилась бы через раз.
type readerHold struct {
	slog.Handler
	hold   time.Duration
	warned chan struct{}
	once   *sync.Once
}

func newReaderHold(next slog.Handler, hold time.Duration) readerHold {
	return readerHold{Handler: next, hold: hold, warned: make(chan struct{}), once: new(sync.Once)}
}

// Enabled пропускает и debug: запись о конце чтения идёт этим уровнем.
func (h readerHold) Enabled(context.Context, slog.Level) bool { return true }

func (h readerHold) Handle(ctx context.Context, r slog.Record) error {
	switch r.Message {
	case msgPongMissing:
		h.once.Do(func() { close(h.warned) })
	case msgReadStopped:
		select {
		case <-h.warned:
		case <-time.After(h.hold):
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h readerHold) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h readerHold) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

// Клиент, закрывший соединение, пока ping сервера ждёт pong, — не мёртвый
// клиент (СК-141): ping обрывается закрытым соединением, а не сроком, и
// записи «pong не пришёл» быть не должно. Раньше горутина ping отличала конец
// сессии только по её отмене, а сессия отменяется, когда читатель вернулся, —
// и обычное закрытие вкладки, пришедшееся на ожидание pong, давало warn о
// мёртвом клиенте (под -race — в 17 случаях из 20).
func TestPeerCloseDuringPingWaitIsNotMissingPong(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) {
		o.PingInterval = 100 * time.Millisecond
		o.Logger = slog.New(newReaderHold(o.Logger.Handler(), wsWait/4))
	})
	c := dialRaw(t, h, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	// Ping сервера — без ответа: дальше pong ждёт горутина ping.
	for {
		op, _, err := c.next()
		require.NoErrorf(t, err, "ping сервера обязан прийти")
		if op == opPing {
			break
		}
	}
	require.NoErrorf(t, c.send(opClose, []byte{0x03, 0xe8}), "кадр закрытия 1000 уходит")
	for {
		if _, _, err := c.next(); err != nil {
			break
		}
	}

	ended, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	require.NoErrorf(t, h.server.WaitSessions(ended), "сессия обязана закончиться")
	_, warned := h.logs.find(msgPongMissing)
	assert.Falsef(t, warned, "закрытие клиентом во время ожидания pong — не отсутствие pong, лог: %v", h.logs.all())
}
