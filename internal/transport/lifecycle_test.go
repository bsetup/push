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

// Соединение любого вида уносит с собой всё, что под него завели: после
// десятков циклов «открыть — обслужить — закрыть» число горутин процесса
// возвращается к исходному (NFR-26). Аудит П4 проверял это сквозным прогоном
// всех путей ухода соединения — штатное закрытие клиентом, обрыв без кадра
// закрытия, вытеснение 4029, переполнение буфера писателя, таймаут, ответ и
// уход клиента long-polling — и утечек не нашёл; тест держит этот результат.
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
		// WebSocket: сообщение и штатное закрытие клиентом.
		c := h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		h.publishFast(t, chanOther, `"x"`)
		_, _, err := read(t, c)
		require.NoErrorf(t, err, "сообщение обязано дойти до WebSocket-клиента")
		_ = c.Close(websocket.StatusNormalClosure, "")
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "закрытое клиентом соединение обязано уйти из реестра")

		// WebSocket: обрыв клиентом без кадра закрытия.
		c = h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		_ = c.CloseNow()
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "оборванное соединение обязано уйти из реестра")

		// WebSocket: вытеснение лимитом соединений канала (4029).
		old := h.mustDial(t, subscribeTargetWS(pair))
		h.awaitSubscribed(t, 1)
		fresh := h.mustDial(t, subscribeTargetWS(pair))
		expectClose(t, old, protocol.CodeTooManyConnections)
		_ = fresh.Close(websocket.StatusNormalClosure, "")
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "вытесненное и закрытое соединения обязаны уйти из реестра")

		// WebSocket: переполнение буфера писателя (ADR-0005).
		c = h.mustDial(t, wsTarget(t, chanOther))
		h.awaitSubscribed(t, 1)
		gate.block()
		for range 3 {
			h.publishFast(t, chanOther, `"y"`)
		}
		require.Eventuallyf(t, empty, wsWait, time.Millisecond, "переполненное соединение обязано уйти из реестра")
		gate.release()
		_ = c.CloseNow()

		// Long-polling: таймаут опроса, ответ с данными, уход клиента.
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

	// Прогрев: пулы, таймеры рантайма и горутины слушателя заводятся первым
	// циклом и живут дальше — они базой и считаются.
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
		// Сообщение собирается после ожидания: аргументы Eventually
		// вычисляются до него, и фактического числа горутин в них не было бы.
		t.Fatalf("после %d циклов по шесть соединений число горутин обязано вернуться к базе %d, а не расти: сейчас %d",
			cycles, base, runtime.NumGoroutine())
	}
}
