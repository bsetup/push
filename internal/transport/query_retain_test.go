package transport

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Подписка берёт из разобранного query CHANNEL_ID и курсор и отпускает его до
// ожидания (причина — takeSubscription); удерживается только строка запроса,
// которую держит net/http.

// retainSize — длина query случаев удержания.
const retainSize = 512 << 10

// heapInUse — живая куча после сборки мусора.
func heapInUse() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// WebSocket-сессия с длинным query не держит его разобранным: живая куча после
// апгрейда выросла меньше чем на 4×retainSize.
func TestWebSocketSessionDoesNotRetainParsedQuery(t *testing.T) {
	h := newWSHarness(t)
	target := wsTarget(t, chanPrivate, largeQuery(retainSize))
	before := heapInUse()

	c, _, err := h.dial(t, target, nil)
	require.NoErrorf(t, err, "апгрейд с подписанным каналом и длинным query обязан проходить")
	h.awaitSubscribed(t, 1)
	held := int64(heapInUse()) - int64(before)

	assert.Lessf(t, held, int64(4*retainSize),
		"живая сессия с query в %d КиБ держит %d КиБ кучи: разобранный query удерживается", retainSize>>10, held>>10)
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
}

// Опрос long-polling, ждущий сообщения, не держит query разобранным: куча
// выросла меньше чем на 4×retainSize.
func TestParkedPollDoesNotRetainParsedQuery(t *testing.T) {
	h := newFullHarness(t, longPoll)
	ctx, leave := context.WithCancel(t.Context())
	r := get(t, subscribeTarget(t, chanPrivate, largeQuery(retainSize))).WithContext(ctx)
	before := heapInUse()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.do(r).Body.Close()
	}()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"опрос обязан встать в реестр")
	held := int64(heapInUse()) - int64(before)
	leave()
	<-done

	assert.Lessf(t, held, int64(4*retainSize),
		"ждущий опрос с query в %d КиБ держит %d КиБ кучи: разобранный query удерживается", retainSize>>10, held>>10)
}
