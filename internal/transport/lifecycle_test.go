package transport

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

func TestConnectionLifecyclesLeaveNoGoroutines(t *testing.T) {
	gate := newWriteGate()
	h := newWSHarnessOn(t, gate, func(o *tuning) {
		o.Limits.MaxConnPerChannel = 1
		o.BufferBytes = 600 // два сообщения по 259 байт: третье переполняет
		o.PollTimeout = 50 * time.Millisecond
	})
	pair := channelPair(t, chanPrivate, chanPublic)
	empty := func() bool { return h.core.Hub().Channels() == 0 }

	cycle := func() {
		c := h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		h.publishFast(t, chanOther, `"x"`)
		_, _, err := read(t, c)
		require.NoErrorf(t, err, "сообщение обязано дойти до WebSocket-клиента")
		_ = c.Close(websocket.StatusNormalClosure, "")
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "закрытое клиентом соединение обязано уйти из реестра")

		c = h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		_ = c.CloseNow()
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "оборванное соединение обязано уйти из реестра")

		old := h.mustDial(t, subscribeTargetWS(pair))
		h.awaitSubscribed(t, 1)
		fresh := h.mustDial(t, subscribeTargetWS(pair))
		expectClose(t, old, protocol.CodeTooManyConnections)
		_ = fresh.Close(websocket.StatusNormalClosure, "")
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "вытесненное и закрытое соединения обязаны уйти из реестра")

		c = h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		gate.block()
		for range 3 {
			h.publishFast(t, chanOther, `"y"`)
		}
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "переполненное соединение обязано уйти из реестра")
		gate.release()
		_ = c.CloseNow()

		_ = h.do(get(t, subscribeTarget(t, chanOther))).Body.Close()
		done := h.subscriber(t, chanOther)
		h.publishFast(t, chanOther, `"z"`)
		_ = body(t, <-done)
		ctx, cancel := context.WithCancel(t.Context())
		parked := make(chan struct{})
		go func() {
			defer close(parked)
			_ = h.do(get(t, subscribeTarget(t, chanOther)).WithContext(ctx)).Body.Close()
		}()
		require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
			"опрос обязан припарковаться")
		cancel()
		<-parked
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "ушедший клиент long-polling обязан уйти из реестра")
	}

	// Первый цикл прогревает пулы и горутины до измерения базы.
	cycle()
	base := runtime.NumGoroutine()

	const cycles = 20
	for range cycles {
		cycle()
	}

	settled := assert.Eventually(
		t,
		func() bool { return runtime.NumGoroutine() <= base+2 },
		10*time.Second,
		10*time.Millisecond,
	)
	if !settled {
		// Аргументы Eventually вычисляются до ожидания и дали бы устаревшее число.
		t.Fatalf("после %d циклов по шесть соединений число горутин обязано вернуться к базе %d, а не расти: сейчас %d",
			cycles, base, runtime.NumGoroutine())
	}
}
