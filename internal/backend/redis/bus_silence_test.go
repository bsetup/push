//go:build backends

package redis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

func TestBusBreaksSubscriptionThatStopsAnswering(t *testing.T) {
	px := newProxy(t, requireDSN(t))
	breaks := &busBreaks{}
	b := newSilenceBus(t, px, breaks)
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	px.Freeze()

	env := awaitEnvelope(t, stream, "отметка разрыва замёрзшей подписки")
	assert.Truef(t, env.Broken, "чтение, не дождавшееся ответа, обязано дать отметку разрыва: %+v", env)
	require.Eventuallyf(t, func() bool { return breaks.count() >= 1 }, 5*time.Second, 5*time.Millisecond,
		"разрыв замёрзшей подписки обязан дойти до метрики разрывов шины")
}

func TestBusSubscribeDoesNotWaitForConfirmationForever(t *testing.T) {
	px := newProxy(t, requireDSN(t))
	b := newSilenceBus(t, px, &busBreaks{})
	px.freezeOnAnchor.Store(true)

	opened := make(chan (<-chan push.Envelope), 1)
	go func() {
		stream, _ := b.Subscribe(t.Context())
		opened <- stream
	}()

	var stream <-chan push.Envelope
	select {
	case stream = <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe не вернулся за пять секунд: подтверждение подписки ждётся без срока")
	}
	env := awaitEnvelope(t, stream, "отметка разрыва неподтверждённой подписки")
	assert.Truef(t, env.Broken, "неподтверждённая подписка обязана дать отметку разрыва: %+v", env)
}

func newSilenceBus(t *testing.T, px *proxy, breaks *busBreaks) *Bus {
	t.Helper()
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	b, err := NewBus(BusOptions{
		DSN:               px.dsn(),
		Origin:            "host-b-1-b",
		KeyPrefix:         prefix,
		OpTimeout:         100 * time.Millisecond,
		ReadIdle:          50 * time.Millisecond,
		ReconnectDelay:    10 * time.Millisecond,
		ReconnectMaxDelay: 20 * time.Millisecond,
		OnDisconnect:      breaks.record,
	})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func awaitEnvelope(t *testing.T, stream <-chan push.Envelope, what string) push.Envelope {
	t.Helper()
	select {
	case env, ok := <-stream:
		require.Truef(t, ok, "поток обязан жить: ждали %s", what)
		return env
	case <-time.After(5 * time.Second):
		t.Fatalf("за пять секунд в потоке не появилась %s", what)
		return push.Envelope{}
	}
}

func TestBusSubscribeToFrozenRedisReturnsWithinOpTimeout(t *testing.T) {
	px := newProxy(t, requireDSN(t))
	b := newSilenceBus(t, px, &busBreaks{})
	px.Freeze()

	opened := make(chan (<-chan push.Envelope), 1)
	go func() {
		stream, _ := b.Subscribe(t.Context())
		opened <- stream
	}()

	var stream <-chan push.Envelope
	select {
	case stream = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("Subscribe на замороженный Redis не вернулся за две секунды — двадцать сроков операции шины")
	}
	env := awaitEnvelope(t, stream, "отметка разрыва неустановленной подписки")
	assert.Truef(t, env.Broken, "неустановленная подписка обязана дать отметку разрыва: %+v", env)

	px.Thaw()
	env = awaitEnvelope(t, stream, "отметка восстановления подписки без позиции")
	assert.Truef(t, env.Resync, "позиции не было — восстановление обязано быть Resync: %+v", env)
}
