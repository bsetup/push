package transport

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// wsWait — сколько тест ждёт кадра от сервера. Ожидание без срока превратило бы
// упавшее утверждение в зависание до таймаута пакета.
const wsWait = 2 * time.Second

// wsHarness — транспорт на живом слушателе: апгрейд перехватывает соединение, а
// httptest.NewRecorder Hijack не реализует.
type wsHarness struct {
	*harness
	srv *httptest.Server

	// stop отменяет контекст запросов слушателя, как internal/app при остановке
	// процесса.
	stop context.CancelFunc
}

func newWSHarness(t *testing.T, tune ...func(*tuning)) *wsHarness {
	t.Helper()
	return newWSHarnessOn(t, newWriteGate(), tune...)
}

// newWSHarnessOn — тот же стенд на слушателе с управляемой записью.
func newWSHarnessOn(t *testing.T, gate *writeGate, tune ...func(*tuning)) *wsHarness {
	t.Helper()
	h := newFullHarness(t, tune...)
	srv := httptest.NewUnstartedServer(h.handler)
	srv.Listener = gateListener{Listener: srv.Listener, gate: gate}

	// Контекст запросов — общий предок контекстов всех запросов слушателя, как
	// в internal/app: его отмена — сигнал остановки для транспорта
	// (ErrShutdown).
	requests, cancel := context.WithCancelCause(context.Background())
	stop := func() { cancel(ErrShutdown) }
	srv.Config.BaseContext = func(net.Listener) context.Context { return requests }
	srv.Start()
	// Порядок значим: cleanup исполняется в обратном порядке, поэтому клиентские
	// соединения (их cleanup регистрируется позже) закрываются раньше слушателя.
	// Замок снимается первым делом — иначе остановка ждала бы замершего писателя.
	t.Cleanup(func() {
		gate.release()
		stop()
		srv.Close()
	})
	return &wsHarness{harness: h, srv: srv, stop: stop}
}

// wsTarget — путь апгрейда с подписанным приватным каналом.
func wsTarget(t *testing.T, hexChannel string, query ...string) string {
	t.Helper()
	return subscribeTargetWS(channelID(t, hexChannel), query...)
}

// dialWait — срок рукопожатия в тестах. Без него апгрейд, ушедший не туда
// (например, в long-polling, стоящий на задвижке истории теста), вешал бы
// тест до таймаута пакета вместо внятного отказа.
const dialWait = 10 * time.Second

// dial поднимает WebSocket-соединение к слушателю стенда. Контекст держит
// только рукопожатие: после него библиотека его не читает.
func (h *wsHarness) dial(t *testing.T, target string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(h.srv.URL, "http") + target
	ctx, cancel := context.WithTimeout(t.Context(), dialWait)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if c != nil {
		t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, resp, err
}

// mustDial — успешный апгрейд.
func (h *wsHarness) mustDial(t *testing.T, target string) *websocket.Conn {
	t.Helper()
	c, _, err := h.dial(t, target, nil)
	require.NoErrorf(t, err, "апгрейд на %s обязан проходить", target)
	return c
}

// read читает очередной кадр с ограниченным сроком ожидания.
func read(t *testing.T, c *websocket.Conn) (websocket.MessageType, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	return c.Read(ctx)
}

// expectClose ждёт, что сервер закроет соединение кадром close с кодом code и
// текстовой причиной этого кода (FR-18, FR-25).
func expectClose(t *testing.T, c *websocket.Conn, code protocol.Code) {
	t.Helper()
	_, _, err := read(t, c)

	require.Errorf(t, err, "сервер обязан закрыть соединение кодом %d", code)
	var ce websocket.CloseError
	require.ErrorAsf(t, err, &ce, "закрытие обязано прийти кадром close, а не обрывом связи: %v", err)
	assert.Equalf(t, websocket.StatusCode(code.CloseCode()), ce.Code,
		"код закрытия обязан быть %d", code.CloseCode())
	assert.Equalf(t, code.StatusText(), ce.Reason,
		"причина закрытия — текстовое представление кода")
}

// Апгрейд на точный путь маршрута подписки принимается: клиент получает 101 и
// живое соединение (FR-15, site/content/docs/compatibility/routes.md §1.2,
// site/content/docs/compatibility/websocket.md §8.1).
func TestWebSocketUpgradeSucceedsOnExactPath(t *testing.T) {
	h := newWSHarness(t)

	c, resp, err := h.dial(t, wsTarget(t, chanPrivate), nil)

	require.NoErrorf(t, err, "апгрейд на точный путь маршрута подписки обязан проходить")
	require.NotNilf(t, c, "апгрейд обязан вернуть соединение")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode,
		"апгрейд отвечает 101, а не обычным статусом HTTP")
}

// Путь апгрейда сравнивается точно, а HTTP-маршрут по префиксу: апгрейд на тот
// же путь с суффиксом получает отказ рукопожатия, как у ws оригинала, хотя
// обычный GET на него обслужит long-polling (FR-15, site/content/docs/compatibility/routes.md §1.2,
// вектор smoke.py №11). Асимметрия оригинала воспроизводится: клиентский код
// различает эти два случая. Форма отказа —
// TestUpgradeOnSubListenerIsRefusedLikeWS.
func TestWebSocketUpgradeIsRejectedOnSuffixedPath(t *testing.T) {
	h := newWSHarness(t)
	target := "/bitrix/subws/extra-suffix?CHANNEL_ID=" + channelID(t, chanPrivate)

	_, resp, err := h.dial(t, target, nil)

	require.Errorf(t, err, "апгрейд на путь с суффиксом точного сравнения не проходит")
	require.NotNilf(t, resp, "отказ апгрейда обязан прийти обычным ответом HTTP")
	require.Equalf(t, http.StatusBadRequest, status(t, resp),
		"апгрейд мимо пути WebSocket — отказ рукопожатия, как у ws оригинала, а не long-polling")
}

// Апгрейд с чужим Origin принимается: портал и push-сервер живут на разных
// хостах, и Origin браузерного клиента с Host не совпадает. Оригинал заголовок
// не проверяет, а доступ разграничивают подписи каналов (site/content/docs/compatibility/requests.md
// §3, §8.1).
func TestWebSocketAcceptsCrossOriginUpgrade(t *testing.T) {
	h := newWSHarness(t)
	header := http.Header{}
	header.Set("Origin", "https://portal.example")

	_, resp, err := h.dial(t, wsTarget(t, chanPrivate), header)

	require.NoErrorf(t, err, "апгрейд с чужим Origin обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
}

// Отказ по CHANNEL_ID приходит кодом закрытия, а не статусом HTTP: апгрейд у
// оригинала уже состоялся, и addToAdapter закрывает установленное соединение
// (application.js:116-127, site/content/docs/compatibility/errors.md §5.2,
// site/content/docs/compatibility/websocket.md §8.2). Список каналов, в котором не прошёл
// хотя бы один, отбрасывается целиком (FR-03).
func TestWebSocketClosesWrongChannelIDAfterUpgrade(t *testing.T) {
	tests := []struct {
		name    string
		channel string
	}{
		{name: "параметра нет вовсе", channel: ""},
		{name: "не проходит грамматику", channel: "not-a-channel"},
		{name: "подпись не сошлась", channel: chanPrivate + "." + signPrivate(t, chanOther)},
		{name: "второй канал списка обрывает весь список", channel: channelID(t, chanPrivate) + "/" + chanOther},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newWSHarness(t)

			c, resp, err := h.dial(t, "/bitrix/subws/?CHANNEL_ID="+tt.channel, nil)

			require.NoErrorf(t, err, "апгрейд обязан состояться: отказ приходит уже кадром close")
			require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
			expectClose(t, c, protocol.CodeWrongChannelID)
		})
	}
}

// wsBatch читает бинарный кадр и разбирает его как ResponseBatch.
func wsBatch(t *testing.T, c *websocket.Conn) *pb.ResponseBatch {
	t.Helper()
	typ, data, err := read(t, c)

	require.NoErrorf(t, err, "кадр с данными обязан прийти")
	require.Equalf(t, websocket.MessageBinary, typ,
		"в binaryMode кадр бинарный (opcode 0x2) — его тип разбирают разные ветки клиента")
	batch := &pb.ResponseBatch{}
	require.NoErrorf(t, protocol.DecodeFrame(data, batch),
		"кадр обязан разбираться как ResponseBatch, а не как %q", data)
	return batch
}

// wsFrames читает текстовый кадр и разбирает его как легаси-поток.
func wsFrames(t *testing.T, c *websocket.Conn) []protocol.LegacyFrame {
	t.Helper()
	typ, data, err := read(t, c)

	require.NoErrorf(t, err, "кадр с данными обязан прийти")
	require.Equalf(t, websocket.MessageText, typ,
		"вне binaryMode кадр текстовый (opcode 0x1)")
	got, err := protocol.DecodeLegacy(string(data))
	require.NoErrorf(t, err, "кадр обязан быть легаси-потоком, а не %q", data)
	return got
}

// batchBodies — тела всех сообщений батча в порядке следования.
func batchBodies(batch *pb.ResponseBatch) []string {
	var out []string
	for _, resp := range batch.GetResponses() {
		for _, m := range resp.GetOutgoingMessages().GetMessages() {
			out = append(out, m.GetBody())
		}
	}
	return out
}

// awaitSubscribed ждёт регистрации соединения в реестре: апгрейд завершается на
// клиенте раньше, чем обработчик успевает подписаться, и публикация без этого
// ожидания ушла бы в пустоту.
func (h *wsHarness) awaitSubscribed(t *testing.T, channels int) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() >= channels },
		wsWait, time.Millisecond, "соединение обязано зарегистрироваться в реестре (каналов: %d)", channels)
}

// Опубликованное сообщение доходит до подписчика WebSocket. Тип кадра выбирает
// режим соединения: бинарный в binaryMode, текстовый иначе — opcode виден
// клиенту и разбирается разными ветками (site/content/docs/compatibility/websocket.md §8.1).
func TestWebSocketDeliversPublishedMessage(t *testing.T) {
	t.Run("бинарный режим", func(t *testing.T) {
		h := newWSHarness(t)
		c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
		h.awaitSubscribed(t, 1)

		h.publish(t, chanPrivate, `{"n":1}`, 3600)

		batch := wsBatch(t, c)
		require.Lenf(t, batch.GetResponses(), 1, "одно сообщение — один Response")
		assert.Equalf(t, []string{`{"n":1}`}, batchBodies(batch), "тело сообщения доходит как есть")
		msgs := batch.GetResponses()[0].GetOutgoingMessages().GetMessages()
		assert.Lenf(t, msgs[0].GetId(), 13, "идентификатор — 13 сырых байт, не hex-строка")
	})

	t.Run("текстовый режим", func(t *testing.T) {
		h := newWSHarness(t)
		c := h.mustDial(t, wsTarget(t, chanPrivate))
		h.awaitSubscribed(t, 1)

		mid := h.publish(t, chanPrivate, `{"n":1}`, 3600)

		got := wsFrames(t, c)
		require.Lenf(t, got, 1, "одно сообщение — один кадр легаси-потока")
		assert.Equalf(t, `{"n":1}`, got[0].Text, "тело подставляется сырым (ADR-0017)")
		assert.Equalf(t, mid, got[0].MID, "кадр несёт mid сообщения")
	})
}

// Подписка с курсором отдаёт накопленное сразу после апгрейда одним
// Response (application.js:130-160, site/content/docs/compatibility/routes.md §1.5); сам курсор в
// докачку не входит, как у long-polling (FR-14).
func TestWebSocketSendsBacklogByCursor(t *testing.T) {
	h := newWSHarness(t)
	cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)
	h.publish(t, chanPrivate, `{"n":1}`, 3600)
	h.publish(t, chanPrivate, `{"n":2}`, 3600)

	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true", "mid="+cursor.String()))

	batch := wsBatch(t, c)
	require.Lenf(t, batch.GetResponses(), 1,
		"вся докачка уходит одним Response, а не по Response на сообщение")
	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`}, batchBodies(batch),
		"докачка отдаёт всё, что строго позже курсора, и не дублирует сам курсор (FR-14)")
}

// Исходящие коалесцируются в окне defaultBatchWindow: первое сообщение уходит
// немедленно и открывает окно, всё пришедшее за окно уходит одним кадром
// (FR-17, site/content/docs/compatibility/websocket.md §8.2). В накопленном кадре по Response на
// сообщение, как у broadcast оригинала (adapter.js:110-141).
func TestWebSocketCoalescesMessagesInWindow(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	start := time.Now()
	for i := range 5 {
		h.publishFast(t, chanPrivate, fmt.Sprintf(`{"n":%d}`, i))
	}

	first := wsBatch(t, c)
	assert.Lessf(t, time.Since(start), defaultBatchWindow/2,
		"первое сообщение уходит немедленно, а не по истечении окна")
	assert.Equalf(t, []string{`{"n":0}`}, batchBodies(first),
		"первое сообщение уходит отдельным кадром")

	rest := wsBatch(t, c)
	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`}, batchBodies(rest),
		"накопленное за окно уходит одним кадром")
	assert.Lenf(t, rest.GetResponses(), 4,
		"в накопленном кадре по Response на сообщение, а не один Response со списком")
}

// Окно коалесцирования равно 400 мс: значение — часть внешнего контракта
// (FR-17, site/content/docs/compatibility/websocket.md §8.2, websocket.js:46), ключа конфигурации нет.
func TestBatchWindowIsFourHundredMilliseconds(t *testing.T) {
	assert.Equalf(t, 400*time.Millisecond, defaultBatchWindow,
		"окно коалесцирования исходящих — 400 мс, как у оригинала (websocket.js:46)")
}

// Соединение снимается с учёта, когда клиент ушёл: реестр не должен копить
// мёртвые связи.
func TestWebSocketUnsubscribesWhenClientLeaves(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	require.NoErrorf(t, c.Close(websocket.StatusNormalClosure, ""), "клиент обязан закрываться штатно")

	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 0 },
		wsWait, time.Millisecond, "ушедший клиент обязан сниматься с учёта")
}

// Превышение max_conn_per_channel закрывает самую старую связь канала кодом
// 4029, а новое соединение принимается всегда (FR-35,
// site/content/docs/compatibility/errors.md §9.1). Проверяется только у каналов с публичной частью.
func TestWebSocketClosesEvictedConnection(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) { o.Limits.MaxConnPerChannel = 1 })
	pair := channelPair(t, chanPrivate, chanPublic)

	old := h.mustDial(t, subscribeTargetWS(pair))
	h.awaitSubscribed(t, 1)
	fresh := h.mustDial(t, subscribeTargetWS(pair))

	expectClose(t, old, protocol.CodeTooManyConnections)
	h.publishFast(t, chanPrivate, `{"n":1}`)
	assert.NotEmptyf(t, wsFrames(t, fresh), "новое соединение принимается всегда и продолжает получать сообщения")
}

// Переполнение буфера писателя закрывает соединение кодом 1013: клиент
// переподключится и докачает пропущенное по mid (ADR-0005,
// site/content/docs/compatibility/websocket.md §8.2). Прикладного кода у отказа нет: backpressure у
// оригинала не было. Писатель, стоящий на записи, обрывает её сразу (ADR-0043,
// TestOverflowAbortsWriteInProgress).
//
// Буфер — 1000 байт, полбуфера — порог отдачи окна. Первое сообщение уходит
// сразу и открывает окно; второе ждёт в окне (450 байт — меньше порога); третье
// (600) переполняет буфер, пока писатель свободен и ждёт конца окна.
func TestWebSocketClosesOnWriterBufferOverflow(t *testing.T) {
	h := newWSHarness(t, withBuffer(1000))
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)
	overhead := int(protocol.NewOutgoing(&pb.OutgoingMessage{}).Size())
	body := func(cost int) string { return `"` + strings.Repeat("x", cost-overhead-2) + `"` }

	h.publishFast(t, chanPrivate, body(300))
	_, _, err := read(t, c)
	require.NoErrorf(t, err, "первое сообщение уходит сразу")
	h.publishFast(t, chanPrivate, body(450))
	h.publishFast(t, chanPrivate, body(600))

	for range 4 {
		if _, _, err = read(t, c); err != nil {
			break
		}
	}
	require.Errorf(t, err, "соединение обязано быть закрыто сервером")
	assert.Equalf(t, websocket.StatusTryAgainLater, websocket.CloseStatus(err),
		"переполнение закрывает соединение штатным кодом транспорта, а не прикладным: %v", err)
}

// subscribeTargetWS — путь апгрейда на готовое значение CHANNEL_ID.
func subscribeTargetWS(channelID string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/subws/?CHANNEL_ID=" + channelID}, query...), "&")
}

// writeGate замораживает запись в соединения слушателя. Без него переполнение
// буфера писателя не воспроизвести: сокет loopback-петли впитывает мегабайты, и
// писатель не встаёт на записи, сколько ни публикуй.
type writeGate struct {
	mu      sync.Mutex
	cond    *sync.Cond
	blocked bool
	// waiting — сколько записей сейчас стоит на замке.
	waiting int
}

// stuck — сколько записей сейчас стоит на замке.
func (g *writeGate) stuck() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiting
}

func newWriteGate() *writeGate {
	g := &writeGate{}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *writeGate) block() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked = true
}

func (g *writeGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked = false
	g.cond.Broadcast()
}

func (g *writeGate) wait() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.blocked {
		g.waiting++
		g.cond.Wait()
		g.waiting--
	}
}

type gateConn struct {
	net.Conn
	gate *writeGate
}

func (c gateConn) Write(p []byte) (int, error) {
	c.gate.wait()
	return c.Conn.Write(p)
}

type gateListener struct {
	net.Listener
	gate *writeGate
}

func (l gateListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return gateConn{Conn: c, gate: l.gate}, nil
}

// countingPresence запоминает вызовы Touch: проверить продление меток по всем
// каналам соединения через Online нельзя — Online отвечает «в сети» и по
// подписке, а не по pong.
type countingPresence struct {
	push.Presence
	mu      sync.Mutex
	touched [][]channel.Ref
}

func (p *countingPresence) Touch(ctx context.Context, tenantID string, refs []channel.Ref) error {
	p.mu.Lock()
	p.touched = append(p.touched, slices.Clone(refs))
	p.mu.Unlock()
	return p.Presence.Touch(ctx, tenantID, refs)
}

func (p *countingPresence) calls() [][]channel.Ref {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.touched)
}

// drain вычитывает кадры соединения в фоне: pong клиент отправляет только из
// цикла чтения, и без него heartbeat не проверить.
func drain(t *testing.T, c *websocket.Conn) {
	t.Helper()
	go func() {
		for {
			if _, _, err := c.Read(t.Context()); err != nil {
				return
			}
		}
	}()
}

// Период ping равен 120 секундам, как у оригинала (FR-16,
// site/content/docs/compatibility/websocket.md §8.1, websocket.js:19); своего ключа конфигурации нет,
// сокращает его только limits.online_ttl (TestPingIntervalFollowsOnlineTTL).
func TestPingIntervalIsTwoMinutes(t *testing.T) {
	assert.Equalf(t, 120*time.Second, defaultPingInterval,
		"ping уходит раз в 120 секунд, как у оригинала (websocket.js:19)")
}

// Период ping — меньшее из defaultPingInterval и limits.online_ttl (FR-16,
// ADR-0079): метку присутствия продлевает pong на ping, и при online_ttl короче
// периода метка живого клиента истекала бы между продлениями. Длинный
// online_ttl ping не урежает, без срока присутствия период — умолчание.
func TestPingIntervalFollowsOnlineTTL(t *testing.T) {
	cases := map[string]struct{ onlineTTL, want time.Duration }{
		"online_ttl короче двух минут":  {50 * time.Second, 50 * time.Second},
		"online_ttl длиннее двух минут": {300 * time.Second, 120 * time.Second},
		"online_ttl не задан":           {0, 120 * time.Second},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, allRoutes(), func(o *tuning) { o.OnlineTTL = c.onlineTTL })

			assert.Equalf(t, c.want, h.server.pingInterval,
				"при online_ttl = %s ping обязан идти раз в %s", c.onlineTTL, c.want)
		})
	}
}

// Отсутствие pong к моменту следующего ping рвёт соединение (FR-16). Обрыв
// жёсткий, без кадра закрытия: оригинал вызывает terminate(), а не close()
// (websocket.js:135-144).
func TestWebSocketDropsConnectionWithoutPong(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) { o.PingInterval = 100 * time.Millisecond })
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	// Клиент не читает, поэтому и pong не отвечает: библиотека отвечает на ping
	// из цикла чтения.
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 0 },
		wsWait, time.Millisecond, "соединение без pong обязано быть разорвано к следующему ping")

	_, _, err := read(t, c)
	require.Errorf(t, err, "разорванное соединение обязано давать отказ чтения")
	assert.Equalf(t, websocket.StatusCode(-1), websocket.CloseStatus(err),
		"обрыв жёсткий, кадра закрытия у него нет: %v", err)
	_, logged := h.logs.find("pong не пришёл к следующему ping: соединение обрывается")
	assert.Truef(t, logged, "обрыв по отсутствию pong обязан оставить запись (NFR-13), лог: %v", h.logs.all())
}

// Pong на ping сервера продлевает метки присутствия по всем каналам
// соединения, а не только по первому (FR-16, FR-39, ADR-0009). Ответ на ping
// продлевает метки всегда: ограничение для незапрошенных pong (ADR-0055) на
// него не действует.
func TestWebSocketTouchesPresenceOnPong(t *testing.T) {
	presence := &countingPresence{Presence: memory.NewPresence(memory.PresenceOptions{
		OnlineTTL: testLimits().OnlineTTL.Duration(), OnlineDelta: testLimits().OnlineDelta.Duration(),
	})}
	h := newWSHarness(t, func(o *tuning) {
		o.Presence = presence
		o.PingInterval = 50 * time.Millisecond
	})
	c := h.mustDial(t, subscribeTargetWS(channelID(t, chanPrivate)+"/"+channelID(t, chanOther)))
	drain(t, c)
	h.awaitSubscribed(t, 2)

	require.Eventuallyf(t, func() bool { return len(presence.calls()) >= 3 },
		wsWait, time.Millisecond, "pong обязан продлевать метки присутствия")

	// Первый вызов — сама подписка; дальше идут pong.
	for i, refs := range presence.calls()[1:] {
		assert.Equalf(t, []channel.Ref{
			{Private: mustID(t, chanPrivate)}, {Private: mustID(t, chanOther)},
		}, refs, "pong %d обязан продлевать метки по всем каналам соединения", i+1)
	}
}

// Признаки протокола v5 отвергаются и на апгрейде: тот же код 4001 и та же
// запись в журнале, что на HTTP-маршрутах, соединение не устанавливается
// (FR-48, ADR-0011); запись называет маршрут sub/websocket.
func TestWebSocketUpgradeRejectsProtocolV5(t *testing.T) {
	for _, marker := range []string{"token=test", "jsonRpc=true"} {
		t.Run(marker, func(t *testing.T) {
			h := newWSHarness(t)

			c, resp, err := h.dial(t, wsTarget(t, chanPrivate, marker), nil)

			require.Errorf(t, err, "апгрейд с признаком v5 не должен состояться")
			require.Nilf(t, c, "соединение не должно устанавливаться вовсе")
			assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4001 отображается в HTTP 400")
			assert.Equalf(t, "4001: Protocol v5 is not supported.", body(t, resp),
				"тело отказа — «<код>: <текст>» дословно (FR-25)")
			assert.Zerof(t, h.core.Hub().Channels(), "подписки при этом не возникает")

			rec, ok := h.logs.find("отклонён запрос протокола v5")
			require.Truef(t, ok, "отклонение обязано оставлять запись в логе, лог: %v", h.logs.all())
			assert.Equalf(t, "sub/websocket", rec["route"], "запись обязана называть маршрут апгрейда")
		})
	}
}

// Плановая остановка процесса закрывает WebSocket-соединения кодом 1001
// (site/content/docs/compatibility/websocket.md §10); рассылка SERVER_RESTART и пауза перед закрытием
// описаны в ADR-0007.
func TestWebSocketClosesWithGoingAwayOnShutdown(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	h.stop()

	_, _, err := read(t, c)
	require.Errorf(t, err, "остановка обязана закрывать соединение")
	assert.Equalf(t, websocket.StatusGoingAway, websocket.CloseStatus(err),
		"плановая остановка закрывает WebSocket кодом 1001: %v", err)
}
