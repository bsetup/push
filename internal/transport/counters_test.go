package transport

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// countersSpy — счётчики процесса глазами транспорта. Своя реализация, а не
// internal/stats: транспорту важно, кого и когда он считает, а как счётчик
// устроен внутри — проверяется там, где он живёт.
type countersSpy struct {
	mu         sync.Mutex
	websockets int
	pollings   int
	requests   []string
}

func (c *countersSpy) Request(command string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, command)
}

func (c *countersSpy) WebSocketOpened() { c.add(&c.websockets, 1) }
func (c *countersSpy) WebSocketClosed() { c.add(&c.websockets, -1) }
func (c *countersSpy) PollingOpened()   { c.add(&c.pollings, 1) }
func (c *countersSpy) PollingClosed()   { c.add(&c.pollings, -1) }

func (c *countersSpy) add(field *int, delta int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*field += delta
}

func (c *countersSpy) connections() (websockets, pollings int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.websockets, c.pollings
}

func (c *countersSpy) commands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...)
}

func withCounters(spy *countersSpy) func(*tuning) {
	return func(o *tuning) { o.Counters = spy }
}

// Опрос считается живым соединением всё время, пока запрос припаркован, — так
// же, как у оригинала, где счётчик ведёт регистрация в реестре
// (adapter.js:29,101, docs/compatibility.md §9.2).
func TestPollingIsCountedWhileRequestIsParked(t *testing.T) {
	spy := &countersSpy{}
	h := newFullHarness(t, withCounters(spy))

	// В горутине опроса — assert, а не require: FailNow вне горутины теста
	// не останавливает тест (СК-14).
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
		assert.NoErrorf(t, resp.Body.Close(), "тело ответа опроса обязано закрываться")
	}()

	require.Eventuallyf(t, func() bool {
		_, pollings := spy.connections()
		return pollings == 1
	}, time.Second, time.Millisecond, "припаркованный опрос обязан считаться живым соединением")

	<-done
	ws, pollings := spy.connections()
	assert.Equalf(t, 0, pollings, "завершённый опрос обязан сниматься с учёта")
	assert.Equalf(t, 0, ws, "опрос не WebSocket-соединение")
}

// WebSocket считается живым соединением всё время сессии и снимается с учёта
// при её конце.
func TestWebSocketIsCountedWhileSessionIsAlive(t *testing.T) {
	spy := &countersSpy{}
	h := newWSHarness(t, withCounters(spy))

	c := h.mustDial(t, wsTarget(t, chanPrivate))
	require.Eventuallyf(t, func() bool {
		ws, _ := spy.connections()
		return ws == 1
	}, wsWait, time.Millisecond, "установленное соединение обязано считаться живым")

	require.NoError(t, c.CloseNow())
	require.Eventuallyf(t, func() bool {
		ws, pollings := spy.connections()
		return ws == 0 && pollings == 0
	}, wsWait, time.Millisecond, "закрытое соединение обязано сниматься с учёта")
}

// Команды считаются по имени, по одной записи на Request батча: исполняются
// все Request батча, а не только первый (ADR-0032), и счёт — тоже.
func TestCommandsAreCountedByName(t *testing.T) {
	spy := &countersSpy{}
	h := newFullHarness(t, withCounters(spy))

	batch := &pb.RequestBatch{Requests: []*pb.Request{
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{{
				Receivers: []*pb.Receiver{{Id: idBytes(t, chanPrivate), IsPrivate: true}},
				Body:      `{"module_id":"im"}`,
			}},
		}}},
		{Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{
			Channels: []*pb.ChannelId{{Id: idBytes(t, chanPrivate), IsPrivate: true}},
		}}},
	}}
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч случая обязан кодироваться")

	resp := h.do(post(t, "/bitrix/pub/?binaryMode=true", string(raw)))
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, []string{"incomingMessages", "channelStats"}, spy.commands(),
		"каждая команда батча обязана попадать в счётчик под своим именем")
}

// Текстовая публикация запросом не считается: у оригинала этот путь идёт мимо
// processClientRequest, где счётчик и стоит (routing.js:87-129). Сообщение при
// этом считается — но уже ядром, а не транспортом.
func TestTextPublishIsNotCountedAsRequest(t *testing.T) {
	spy := &countersSpy{}
	h := newFullHarness(t, withCounters(spy))

	r := post(t, publishTarget(chanPrivate), `{"module_id":"im"}`)
	r.Header.Set("Message-Expiry", "3600")
	resp := h.do(r)
	require.NoError(t, resp.Body.Close())

	assert.Emptyf(t, spy.commands(), "текстовая публикация в суточные запросы не попадает")
}

// Обе текстовые выдачи считают себя сами — так же, как их считает маршрутизатор
// оригинала (routing.js:63,157).
func TestTextRoutesCountThemselves(t *testing.T) {
	tests := []struct {
		name   string
		target string
		want   string
	}{
		{name: "статистика процессов", target: "/server-stat/", want: "serverStats"},
		{name: "присутствие каналов", target: "/bitrix/pub/?CHANNEL_ID=" + chanPrivate, want: "channelStats"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spy := &countersSpy{}
			h := newFullHarness(t, withCounters(spy), withServerStats(statBody))

			resp := h.do(get(t, tt.target))
			require.Equalf(t, http.StatusOK, resp.StatusCode, "запрос случая обязан обслуживаться")
			require.NoError(t, resp.Body.Close())

			assert.Equalf(t, []string{tt.want}, spy.commands(), "маршрут обязан считать себя под именем %q", tt.want)
		})
	}
}
