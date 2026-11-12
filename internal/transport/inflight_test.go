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

// Запрос, начатый до остановки процесса, остановка дожидается (ADR-0007), и
// ответ ему нужен настоящий. Отмена контекста запросов на остановке будит
// припаркованный опрос и закрывает WebSocket, а короткому запросу — статистике
// каналов, статистике процессов, батчу с ответом — она не повод отвечать
// пустым, «не в сети» или отказом: слушатель публикации закрывается только
// после отмены, и запрос портала, начатый в паузе, застаёт её посреди чтения.

// gate — задвижка шва: entered закрывается, когда шов вызван, hold держит его.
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

// wait держит шов до release или до отмены ctx — так ждёт драйвер, уважающий
// контекст.
func (g *gate) wait(ctx context.Context) error {
	g.enter()
	select {
	case <-g.hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// heldPresence — присутствие, чьё чтение Online стоит на задвижке.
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

// shutdownMidway прогоняет запрос с контекстом, который отменяется остановкой,
// пока шов стоит на задвижке, и отпускает задвижку после отмены.
func shutdownMidway(h *harness, r *http.Request, g *gate) *http.Response {
	ctx, cancel := context.WithCancelCause(r.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(r.WithContext(ctx)) }()
	<-g.entered
	cancel(ErrShutdown)
	g.release()
	return <-done
}

// GET /pub/, застигнутый остановкой посреди чтения присутствия, отвечает
// настоящим присутствием. До исправления чтение отменялось вместе с запросом,
// и портал получал «все не в сети», а журнал — запись об отказе драйвера,
// которого не было.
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

// /server-stat/, застигнутый остановкой посреди сбора, отдаёт собранное, а не
// 500 с записью «запрос не обслужен».
func TestServerStatInFlightAtShutdownAnswersStats(t *testing.T) {
	g := newGate()
	h := newFullHarness(t, func(o *tuning) {
		o.ServerStats = func(ctx context.Context) (string, error) {
			if err := g.wait(ctx); err != nil {
				return "", err
			}
			return statBody, nil
		}
	})

	resp := shutdownMidway(h, get(t, "/server-stat/"), g)

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "начатый до остановки сбор статистики обязан дойти до ответа")
	assert.Equalf(t, statBody, body(t, resp), "тело — то, что собрало ядро")
}

// Батч /rest/ с ответом, застигнутый остановкой, пока ждёт исполнения своей
// публикации, отдаёт кадр ответа. До исправления остановку он принимал за уход
// клиента и не писал ничего: net/http отдавал пустой 200 без Content-Type и без
// разрешающего заголовка CORS — браузер видел сетевую ошибку.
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

// Уход клиента ожидание батча по-прежнему отменяет: писать ответ некому, и
// обработчик не держится до исполнения публикации, — отменяет его только
// остановка процесса, а не всякая отмена контекста запроса.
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
