package transport

import (
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/logrepeat"
)

// Кадр клиента сверх max_payload закрывает соединение кодом 1009, и клиент с
// подписью своего канала повторяет это по кругу — переподключение и кадр.
// Журнал получает одну запись на окно по арендатору, метрика — каждый отказ
// (СК-209); без прореживания каждое соединение стоило строки warn.
func TestOversizedClientFramesAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newWSHarness(t, withMetrics(spy), func(o *tuning) { o.Limits.MaxPayload = 1024 })
	clk := withClock(h.harness)
	oversize := func() {
		c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
		require.NoErrorf(t, c.Write(t.Context(), websocket.MessageBinary, make([]byte, 4096)), "кадр уходит клиентом")
		_, _, err := read(t, c)
		require.Equalf(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err), "сервер закрывает кодом 1009: %v", err)
	}

	const connections = 10
	for range connections {
		oversize()
	}
	require.Eventuallyf(
		t,
		func() bool { return countOf(spy.websocketFailures(), wsOpTooBig) == connections },
		wsWait,
		time.Millisecond,
		"метрика обязана считать каждый отказ, получено %d",
		countOf(spy.websocketFailures(), wsOpTooBig),
	)

	assertThinned(t, h.harness, "кадр клиента больше предела: соединение закрыто кодом 1009", connections, func() {
		clk.advance(logrepeat.DefaultWindow)
		oversize()
	})
	assert.Equalf(t, connections+1, countOf(spy.websocketFailures(), wsOpTooBig), "и отказ следующего окна сосчитан")
}

// countOf — сколько раз value встречается в values.
func countOf(values []string, value string) int {
	n := 0
	for _, v := range values {
		if v == value {
			n++
		}
	}
	return n
}
