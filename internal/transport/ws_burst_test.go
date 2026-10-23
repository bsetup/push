package transport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Всплеск одному соединению равен составу партии конвейера (ADR-0040), а не
// числу сообщений за одну запись в сокет: запрос PHP из ста сообщений одному
// каналу — законная форма при умолчании max_messages_per_request. Очередь
// соединения ограничена только байтами (поправка ADR-0043, Ф-В1); на коде до
// финальной проверки шестьдесят пятое сообщение закрывало исправный WebSocket
// кодом 1013, а эфемерные сообщения всплеска терялись насовсем.

// burstRequest — батч издателя из n сообщений одному приватному каналу.
func (h *harness) burstRequest(t *testing.T, hexChannel string, n int, expiry uint32) push.PublishRequest {
	t.Helper()
	msgs := make([]*pb.IncomingMessage, 0, n)
	for i := range n {
		msgs = append(msgs, &pb.IncomingMessage{
			Receivers: []*pb.Receiver{{Id: idBytes(t, hexChannel), IsPrivate: true}},
			Body:      fmt.Sprintf(`{"n":%d}`, i),
			Expiry:    expiry,
		})
	}
	return push.PublishRequest{Tenant: h.tenantOf(t, "", ""), Trust: push.Trusted,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs}},
		}}}}
}

// burstReachesWebSocket публикует батч из n эфемерных сообщений единственному
// подписчику WebSocket и утверждает, что он получил их все, по порядку, без
// закрытия соединения. Запись в сокет стоит на замке, пока конвейер рассылает
// батч: писатель стоит на записи первого сообщения, а остальные копятся в
// очереди соединения, — так всплеск не зависит от того, успевает ли писатель
// вычитывать очередь между рассылками (под -race успевал).
func burstReachesWebSocket(t *testing.T, n int) {
	t.Helper()
	gate := newWriteGate()
	h := newWSHarnessOn(t, gate, func(o *tuning) { o.Limits.MaxMessagesPerRequest = n })
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	c.SetReadLimit(1 << 24)
	h.awaitSubscribed(t, 1)

	gate.block()
	t.Cleanup(gate.release)
	_, err := h.core.Publish(t.Context(), h.burstRequest(t, chanPrivate, n, 0))
	require.NoErrorf(t, err, "батч из %d сообщений в пределах лимитов обязан приниматься", n)
	require.Eventuallyf(t, func() bool { return gate.stuck() > 0 }, wsWait, time.Millisecond,
		"писатель обязан встать на записи первого сообщения")
	gate.release()

	var got []string
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for len(got) < n {
		_, data, err := c.Read(ctx)
		require.NoErrorf(t, err, "получено %d из %d: исправный подписчик не закрывается всплеском", len(got), n)
		frames, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		got = append(got, bodies(frames)...)
	}
	want := make([]string, 0, n)
	for i := range n {
		want = append(want, fmt.Sprintf(`{"n":%d}`, i))
	}
	assert.Equalf(t, want, got, "всплеск из %d эфемерных сообщений доходит целиком и по порядку", n)
}

// Запрос PHP из ста сообщений — предел по умолчанию.
func TestWebSocketGetsBatchOfHundredWhole(t *testing.T) { burstReachesWebSocket(t, 100) }

// Партия конвейера — до тысячи сообщений (partMessages): батч на всю партию.
func TestWebSocketGetsPartitionOfThousandWhole(t *testing.T) { burstReachesWebSocket(t, 1000) }

// Припаркованный опрос long-polling забирает из всплеска одно сообщение и
// отвечает; остальное лежит в его очереди до снятия. Это не переполнение: на
// коде до финальной проверки всплеск больше шестидесяти четырёх сообщений
// писал «соединение закрыто реестром … буфер писателя переполнен» на каждый
// такой опрос, и оператор видел медленных клиентов там, где их нет (Ф-М1).
// Ответ опроса стоит на замке, пока конвейер рассылает батч: так всплеск
// целиком застаёт соединение в реестре, сколь бы быстро опрос ни ответил.
func TestLongPollBurstIsNotWriterOverflow(t *testing.T) {
	h := newFullHarness(t)
	w := &heldWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), hold: make(chan struct{})}
	t.Cleanup(w.release)
	done := make(chan struct{})
	go func() {
		h.handler.ServeHTTP(w, get(t, subscribeTarget(t, chanPrivate)))
		close(done)
	}()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > 0 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться до публикации")

	_, err := h.core.Publish(t.Context(), h.burstRequest(t, chanPrivate, 100, 3600))
	require.NoErrorf(t, err, "батч из ста сообщений обязан приниматься")
	<-w.writing
	w.release()
	<-done
	resp := w.Result()
	require.Equalf(t, http.StatusOK, resp.StatusCode, "опрос отвечает живым сообщением")
	assert.Equalf(t, []string{`{"n":0}`}, bodies(frames(t, resp)), "опрос отвечает первым сообщением всплеска")

	_, overflowed := h.logs.find("соединение закрыто реестром")
	assert.Falsef(t, overflowed, "всплеск в пределах байт буфера — не переполнение: %v", h.logs.all())
}

// heldWriter — ответ, чья запись стоит, пока его не отпустят: writing
// закрывается на первой записи тела.
type heldWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	hold    chan struct{}
	once    sync.Once
	opened  sync.Once
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.opened.Do(func() { close(w.writing) })
	<-w.hold
	return w.ResponseRecorder.Write(p)
}

func (w *heldWriter) release() { w.once.Do(func() { close(w.hold) }) }
