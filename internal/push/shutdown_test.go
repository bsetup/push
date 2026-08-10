package push

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// SERVER_RESTART уходит подписчику тем же конвертом, что и обычное сообщение:
// клиентский JS разбирает его тем же кодом, а команду узнаёт по module_id и
// command внутри тела (docs/compatibility.md §10, ADR-0007).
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

// Идентификатор команде выдаёт хранилище, как и любому другому сообщению:
// клиент ведёт по нему курсор сессии, и выдуманный mid сбил бы докачку после
// переподключения (ADR-0002).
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

	core.Wait()
	assert.Emptyf(t, store.appends(), "эфемерная команда в хранилище не пишется (FR-28)")
}

// Недоступное хранилище не выдаст mid — и команда такому арендатору не уходит
// вовсе. Отправить её с выдуманным идентификатором было бы хуже, чем не
// отправить: клиент запомнил бы его курсором сессии (NFR-13).
func TestBroadcastShutdownSkipsTenantWithoutMessageID(t *testing.T) {
	h := hub.New(hub.Options{})
	store := newFakeStore()
	store.nextErr = errors.New("хранилище недоступно")
	spy := &metricsSpy{}
	core := newCore(t, Options{Hub: h, Store: store, Metrics: spy})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	sent := core.BroadcastShutdown(t.Context())

	assert.Zerof(t, sent, "без mid команду отправлять нечем")
	assert.Emptyf(t, conn.Out(), "соединение не должно получить команду без идентификатора")
	_, _, _, failures := spy.snapshot()
	assert.Containsf(t, failures, "store/next_id", "отказ выдачи mid обязан считаться, получено %v", failures)
}
