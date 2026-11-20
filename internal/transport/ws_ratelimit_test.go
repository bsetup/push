package transport

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// frozenRateLimit — ограничитель маршрутов браузера с корзиной в burst запросов
// и замёрзшими часами: корзина не восполняется посреди проверки, и исход
// каждого запроса решает только счёт.
func frozenRateLimit(burst int) func(*tuning) {
	at := time.Unix(1785874935, 0)
	return func(o *tuning) {
		o.Limits.RateLimitEnabled = true
		o.Limits.RateLimitSubRPS = 1
		o.Limits.RateLimitSubBurst = burst
		o.Now = func() time.Time { return at }
	}
}

// ownStats — channelStats по публичному каналу самого соединения: команда с
// ответом, и её исполнение видно кадром.
func ownStats(t *testing.T) *pb.RequestBatch {
	t.Helper()
	return statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)})
}

// Кадр команды по открытому WebSocket — тот же запрос, что POST /rest/, и
// ограничитель считает его наравне с ним: апгрейд берёт из корзины один
// запрос, каждый кадр команды — ещё один, а кадр сверх корзины закрывает
// соединение кодом 4029 (ADR-0058). Иначе включённый лимит обходился бы
// одним соединением.
func TestWebSocketCommandFramesCountAgainstRateLimit(t *testing.T) {
	const burst = 3
	h := newWSHarness(t, frozenRateLimit(burst))
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	for i := range burst - 1 {
		wsSend(t, c, ownStats(t))
		resp := wsBatch(t, c).GetResponses()
		require.Lenf(t, resp, 1, "кадр %d укладывается в корзину (апгрейд взял один запрос из %d) и получает ответ",
			i+1, burst)
	}

	wsSend(t, c, ownStats(t))
	expectClose(t, c, protocol.CodeTooManyConnections)
}

// Кадр и /rest/ одного источника делят корзину: класс маршрута один, и
// переход с одного пути на другой не удваивает частоту (ADR-0058).
func TestWebSocketCommandFramesShareBucketWithRest(t *testing.T) {
	h := newWSHarness(t, frozenRateLimit(2))
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	raw, err := protocol.EncodeFrame(ownStats(t))
	require.NoErrorf(t, err, "батч запроса обязан кодироваться")
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		h.srv.URL+restTarget(channelPair(t, chanPrivate, chanPublic)), bytes.NewReader(raw))
	require.NoErrorf(t, err, "запрос /rest/ обязан собираться")
	resp, err := h.srv.Client().Do(r)
	require.NoErrorf(t, err, "запрос /rest/ обязан доходить до стенда")
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, http.StatusOK, resp.StatusCode, "/rest/ берёт из корзины второй, последний запрос")

	wsSend(t, c, ownStats(t))
	expectClose(t, c, protocol.CodeTooManyConnections)
}

// Пока ограничитель выключен (умолчание limits.rate_limit_enabled, ADR-0018),
// кадры команд им не считаются: каждый из четырёх кадров получает ответ.
func TestWebSocketCommandFramesAreNotLimitedByDefault(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	for i := range 4 {
		wsSend(t, c, ownStats(t))
		assert.Lenf(t, wsBatch(t, c).GetResponses(), 1,
			"без limits.rate_limit_enabled кадр %d обязан получать ответ, как и прежде", i+1)
	}
}
