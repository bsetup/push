package transport

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// streamBus — шина, поток которой подаёт тест, а отправленное на неё
// копится: так выглядит кластер без живого драйвера шины.
type streamBus struct {
	mu     sync.Mutex
	sent   []push.Envelope
	stream chan push.Envelope
}

func newStreamBus() *streamBus { return &streamBus{stream: make(chan push.Envelope)} }

func (b *streamBus) Publish(_ context.Context, envs ...push.Envelope) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, envs...)
	return nil
}

func (b *streamBus) Subscribe(context.Context) (<-chan push.Envelope, error) { return b.stream, nil }

func (b *streamBus) envelopes() []push.Envelope {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]push.Envelope(nil), b.sent...)
}

// Сосед публикует m1 за разрыв подписки на шину, а здешняя публикация L
// получает mid позже и уже ушла клиенту: опрос паркуется с курсором L.
// Драйвер, доказавший непрерывность, ставит отметку Resumed с конвертом m1, и
// опрос отвечает m1 живьём с Last-Message-Id = m1: курсор клиента
// откатывается к пропущенному. Следующий опрос с курсором m1 получает L
// повтором — повтор принят, как опоздавший конверт кластера (ADR-0080).
func TestLongPollGetsMissedPeerMessageAfterBusResumed(t *testing.T) {
	bus := newStreamBus()
	var store push.Store
	h := newFullHarness(t, func(o *tuning) {
		o.PollTimeout = time.Minute
		store = memory.NewStore(memory.StoreOptions{
			MessageTTL: o.Limits.MessageTTL.Duration(), ChannelTTL: o.Limits.ChannelTTL.Duration(),
		})
		o.Store, o.Bus = store, bus
	})
	consume(t, h.core)
	peerBus := newStreamBus()
	peer := push.New(push.Options{Store: store, Bus: peerBus, Presence: memory.NewPresence(memory.PresenceOptions{}),
		Origin: "host-2-11111-0badc0de", Limits: testLimits()})

	_, err := peer.Publish(t.Context(), h.publishRequest(t, chanPrivate, `"m1"`))
	require.NoErrorf(t, err, "публикация m1 на соседе обязана проходить")
	require.NoErrorf(t, peer.Drain(t.Context()), "конверт m1 обязан уйти на шину соседа")
	missed := peerBus.envelopes()
	require.Lenf(t, missed, 1, "сосед отправляет на шину один конверт")
	m1, err := protocol.MessageIDFromBytes(missed[0].Message.GetId())
	require.NoErrorf(t, err, "конверт несёт выданный хранилищем mid")
	last := h.publish(t, chanPrivate, `"L"`, 3600)
	require.Negativef(t, m1.Compare(last), "m1 получил mid раньше L из общего счётчика: %s < %s", m1, last)

	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid="+last.String())) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"опрос с курсором L обязан припарковаться: после L истории нет")

	bus.stream <- push.Envelope{Resumed: true, Missed: missed}

	select {
	case resp := <-done:
		require.Equalf(t, http.StatusOK, resp.StatusCode, "опрос отвечает пропущенным живьём")
		assert.Equalf(t, m1.String(), resp.Header.Get("Last-Message-Id"),
			"курсор следующего опроса — m1: клиент откатывается к пропущенному")
		assert.Equalf(t, []string{`"m1"`}, bodies(frames(t, resp)), "ответ — m1, пропущенный за разрыв")
	case <-time.After(wsWait):
		t.Fatalf("опрос обязан ответить m1 сразу после отметки Resumed")
	}

	again := h.do(get(t, subscribeTarget(t, chanPrivate)+"&mid="+m1.String()))
	require.Equalf(t, http.StatusOK, again.StatusCode, "после курсора m1 в истории есть L")
	assert.Equalf(t, []string{`"L"`}, bodies(frames(t, again)), "L приходит повтором: клиент отбрасывает его сам")
}

// consume запускает приём с шины ядра на время теста.
func consume(t *testing.T, core *push.Core) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = core.Consume(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}
