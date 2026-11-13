package transport

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countersSpy — счётчики процесса глазами транспорта. Своя реализация, а не
// internal/stats: транспорту важно, кого и когда он считает, а как счётчик
// устроен внутри — проверяется там, где он живёт.
type countersSpy struct {
	mu         sync.Mutex
	websockets int
	pollings   int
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

func withCounters(spy *countersSpy) func(*tuning) {
	return func(o *tuning) { o.Counters = spy }
}

// Опрос считается живым соединением всё время, пока запрос припаркован, — так
// же, как у оригинала, где счётчик ведёт регистрация в реестре
// (adapter.js:29,101).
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
