package push

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

func TestBroadcastShutdownSendsRestartCommandToSubscriber(t *testing.T) {
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	sent := core.BroadcastShutdown(t.Context())

	require.Equalf(t, 1, sent, "команда обязана уйти каждому подписанному соединению")
	msg := receive(t, conn)
	assert.Equalf(t, `{"module_id":"pull","command":"SERVER_RESTART","params":{}}`, msg.GetBody(),
		"тело команды — обычное прикладное сообщение модуля pull (§10)")
	assert.Equalf(t, pb.SenderType_BACKEND, msg.GetSender().GetType(),
		"команду шлёт сервер, а не клиент")
	assert.Zerof(t, msg.GetExpiry(),
		"команда эфемерна: докачивать предупреждение об остановке после переподключения бессмысленно (FR-28)")
}

func TestBroadcastShutdownTakesMessageIDFromStore(t *testing.T) {
	h := hub.New(hub.Options{})
	store := newFakeStore()
	core := newCore(t, Options{Hub: h, Store: store})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	core.BroadcastShutdown(t.Context())

	msg := receive(t, conn)
	id, err := protocol.MessageIDFromBytes(msg.GetId())
	require.NoErrorf(t, err, "команда обязана нести разбираемый mid")
	assert.Equalf(t, base.Unix(), int64(msg.GetCreated()),
		"created обязан совпадать со временем создания, зашитым в mid (%s)", id)

	assert.Emptyf(t, store.appends(), "эфемерная команда в хранилище не пишется (FR-28)")
}

func TestBroadcastShutdownSkipsTenantWithoutMessageID(t *testing.T) {
	h := hub.New(hub.Options{})
	store := newFakeStore()
	store.commitErr = errors.New("хранилище недоступно")
	spy := &metricsSpy{}
	core := newCore(t, Options{Hub: h, Store: store, Metrics: spy})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	sent := core.BroadcastShutdown(t.Context())

	assert.Zerof(t, sent, "без mid команду отправлять нечем")
	assert.Zerof(t, conn.Queued(), "соединение не должно получить команду без идентификатора")
	_, _, _, failures := spy.snapshot()
	assert.Containsf(t, failures, "store/commit", "отказ фиксации обязан считаться, получено %v", failures)
}

func TestBroadcastShutdownMidIsGreaterThanEveryBroadcast(t *testing.T) {
	store := newGatedNext(t)
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	published := runAsync(context.Background(), core, publishBatch(t, 1, 1))
	<-store.held
	warned := make(chan int, 1)
	go func() { warned <- core.BroadcastShutdown(context.Background()) }()

	if got := awaitOut(conn, 300*time.Millisecond); got != nil {
		t.Fatalf("предупреждение %q обогнало публикацию, стоящую на выдаче mid", got.Message.GetBody())
	}
	store.open()
	require.NoErrorf(t, <-published, "публикация обязана исполниться")

	first, second := receive(t, conn), receive(t, conn)
	assert.NotContainsf(t, first.GetBody(), "SERVER_RESTART", "первой приходит публикация, получившая mid раньше")
	assert.Containsf(t, second.GetBody(), "SERVER_RESTART", "предупреждение приходит последним")
	firstID, err := protocol.MessageIDFromBytes(first.GetId())
	require.NoErrorf(t, err, "mid публикации обязан разбираться")
	restartID, err := protocol.MessageIDFromBytes(second.GetId())
	require.NoErrorf(t, err, "mid предупреждения обязан разбираться")
	assert.Positivef(
		t,
		restartID.Compare(firstID),
		"mid предупреждения %s обязан быть больше разосланного %s",
		restartID,
		firstID,
	)
	assert.Equalf(t, 1, <-warned, "предупреждение доставлено одному соединению")
}

func TestBroadcastShutdownGivesUpAtDeadline(t *testing.T) {
	store := newGatedNext(t)
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	published := runAsync(context.Background(), core, publishBatch(t, 1, 1))
	<-store.held
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	warned := make(chan int, 1)
	go func() { warned <- core.BroadcastShutdown(ctx) }()

	select {
	case n := <-warned:
		assert.Zerof(t, n, "не дождавшись конвейера, предупреждение никому не ушло")
	case <-time.After(2 * time.Second):
		t.Fatalf("остановка ждёт зависший конвейер дольше своего срока")
	}
	store.open()
	require.NoErrorf(t, <-published, "публикация обязана исполниться")
}
