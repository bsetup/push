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
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type gate struct {
	entered chan struct{}
	enter   func()
	hold    chan struct{}
	release func()
}

func newGate() *gate {
	g := &gate{entered: make(chan struct{}), hold: make(chan struct{})}
	g.enter = sync.OnceFunc(func() { close(g.entered) })
	g.release = sync.OnceFunc(func() { close(g.hold) })
	return g
}

func (g *gate) wait(ctx context.Context) error {
	g.enter()
	select {
	case <-g.hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type heldPresence struct {
	push.Presence
	gate *gate
}

func (p heldPresence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	if err := p.gate.wait(ctx); err != nil {
		return nil, err
	}
	return p.Presence.Online(ctx, tenant, rcpt)
}

func shutdownMidway(h *harness, r *http.Request, g *gate) *http.Response {
	ctx, cancel := context.WithCancelCause(r.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(r.WithContext(ctx)) }()
	<-g.entered
	cancel(ErrShutdown)
	g.release()
	return <-done
}

func TestChannelStatsInFlightAtShutdownAnswersPresence(t *testing.T) {
	g := newGate()
	h := newFullHarness(t, func(o *tuning) {
		o.Presence = heldPresence{Presence: memory.NewPresence(memory.PresenceOptions{
			OnlineTTL: o.Limits.OnlineTTL.Duration(), OnlineDelta: o.Limits.OnlineDelta.Duration(),
		}), gate: g}
		o.Core = newCore(o)
	})
	h.online(t, privateRef(t, chanPrivate))

	resp := shutdownMidway(h, get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate), g)

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "статистика каналов обязана отдаваться успехом")
	assert.Equalf(t, `{"infos":[{"channel":"`+chanPrivate+`","subscribers":1}]}`, body(t, resp),
		"канал с подписчиком в сети и на остановке: ответ — присутствие, а не «все не в сети»")
	_, failed := h.logs.find("присутствие каналов не прочитано: отвечаем «не в сети»")
	assert.Falsef(t, failed, "остановка — не отказ драйвера присутствия, лог: %v", h.logs.all())
}

func TestRestAnswerInFlightAtShutdownAnswersFrame(t *testing.T) {
	st := (*hookStore)(nil)
	h := newFullHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	batch := incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic)))
	batch.Requests = append(batch.Requests,
		statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}).GetRequests()...)
	held, release := st.gateCommit()
	g := &gate{entered: make(chan struct{}), hold: make(chan struct{})}
	g.release = release
	go func() { <-held; close(g.entered) }()

	resp := shutdownMidway(h, postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), batch), g)

	require.Equalf(t, http.StatusOK, resp.StatusCode, "батч с ответом обязан отвечать успехом")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"ответ батча — кадр protobuf, а не пустой ответ без заголовков")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит на каждом ответе")
	got := batchOf(t, resp)
	require.Lenf(t, got.GetResponses(), 1, "кадр несёт ответ channelStats: %v", got)
	assert.NotNilf(t, got.GetResponses()[0].GetChannelStats(), "ответ — статистика каналов: %v", got)
}

func TestRestAnswerStopsWaitingWhenClientLeaves(t *testing.T) {
	st := (*hookStore)(nil)
	h := newFullHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	batch := incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic)))
	batch.Requests = append(batch.Requests,
		statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}).GetRequests()...)
	held, release := st.gateCommit()
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	r := postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), batch).WithContext(ctx)
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(r) }()
	<-held

	cancel()

	require.Eventuallyf(t, func() bool { return len(done) == 1 }, wsWait, time.Millisecond,
		"ушедший клиент не держит обработчик до исполнения публикации")
	release()
	for _, rec := range h.logs.all() {
		assert.NotEqualf(t, "ERROR", rec["level"], "уход клиента — не отказ сервера: %v", rec)
	}
}
