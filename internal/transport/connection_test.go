package transport

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// subscription регистрирует соединение в реестре и заворачивает его так же, как
// это делает обработчик подписки.
func subscription(t *testing.T, h *hub.Hub, refs []channel.Ref, maxPerChannel int) (*hub.Conn, *Connection) {
	t.Helper()
	conn := h.Add("portal", refs, maxPerChannel)
	return conn, newConnection(conn, nil)
}

func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	return channel.Ref{Private: mustID(t, hexID)}
}

// Сообщение, доставленное на границе таймаута, обязано выиграть у истёкшего
// контекста: при двух готовых case select выбирает равновероятно, и без этого
// правила эфемерное сообщение (expiry = 0, FR-28) терялось бы навсегда — в
// хранилище его нет.
func TestConnectionPrefersPendingMessageOverExpiredContext(t *testing.T) {
	h := hub.New(hub.Options{Logger: discardLogger()})
	refs := []channel.Ref{privateRef(t, chanPrivate)}
	_, conn := subscription(t, h, refs, 0)

	require.Equalf(t, 1, h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "на границе таймаута"}),
		"сообщение обязано попасть в буфер соединения")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	msg, reason := conn.Next(ctx)

	require.NotNilf(t, msg, "уже доставленное сообщение обязано выиграть у истёкшего контекста")
	assert.Equalf(t, "на границе таймаута", msg.Message.GetBody(), "отдаётся именно доставленное сообщение")
	assert.Equalf(t, hub.ReasonActive, reason, "соединение при этом остаётся живым")
}

// Пустое ожидание по истечении контекста — это таймаут long-polling, а не
// выбытие соединения.
func TestConnectionReturnsNothingOnExpiredContext(t *testing.T) {
	h := hub.New(hub.Options{Logger: discardLogger()})
	_, conn := subscription(t, h, []channel.Ref{privateRef(t, chanPrivate)}, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	msg, reason := conn.Next(ctx)

	assert.Nilf(t, msg, "сообщений не было — отдавать нечего")
	assert.Equalf(t, hub.ReasonActive, reason, "истёкший контекст не является причиной выбытия соединения")
}

// Вытеснение лимитом max_conn_per_channel несёт прикладной код 4029 (FR-35):
// связь занята более новым соединением, и следующий опрос упрётся в тот же
// лимит — сообщить об этом важнее, чем отдать очередное сообщение.
func TestConnectionReportsEvictionCode(t *testing.T) {
	h := hub.New(hub.Options{Logger: discardLogger()})
	refs := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanOther), HasPublic: true}}
	_, first := subscription(t, h, refs, 1)
	subscription(t, h, refs, 1)

	msg, reason := first.Next(t.Context())

	assert.Nilf(t, msg, "вытесненное соединение сообщений не получает")
	require.Equalf(t, hub.ReasonEvicted, reason, "самая старая связь канала обязана уступить место новой")

	code, ok := protocol.CodeOf(closedError{reason: reason})
	require.Truef(t, ok, "причина выбытия обязана доезжать до общей таблицы отображения ошибки в код")
	assert.Equalf(t, "4029: Too many connections", code.StatusText(), "вытеснение отдаётся клиенту кодом 4029")
}

// Переполнение буфера прикладного кода не имеет (ADR-0005), но сообщение, уже
// лежавшее в очереди, теряться не должно: клиент получит его этим же ответом, а
// остальное докачает по mid.
func TestConnectionDeliversPendingMessageOnOverflow(t *testing.T) {
	// Триста байт — одно сообщение (тело плюс 256): второе переполняет.
	h := hub.New(hub.Options{BufferBytes: 300, Logger: discardLogger()})
	refs := []channel.Ref{privateRef(t, chanPrivate)}
	conn, wrapped := subscription(t, h, refs, 0)

	h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "первое"})
	h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "второе, буфер полон"})
	require.Equalf(t, hub.ReasonOverflow, conn.Reason(), "переполнение буфера обязано закрыть соединение")

	msg, reason := wrapped.Next(t.Context())

	require.NotNilf(t, msg, "сообщение, попавшее в очередь до переполнения, обязано дойти до клиента")
	assert.Equalf(t, "первое", msg.Message.GetBody(), "отдаётся то, что успело попасть в буфер")
	// Какая из двух готовых веток select выиграла — не важно и не проверяется:
	// важно, что прикладного кода у переполнения нет ни в одной из них, иначе
	// клиент получил бы 4029 вместо своего сообщения (ADR-0005).
	assert.Zerof(t, int(reason.Code()), "прикладного кода у переполнения буфера нет")
}

// Живая копия сообщения, уже отданного докачкой (ADR-0039), не уходит
// клиенту ни одной веткой ожидания: ни очередным сообщением, ни остатком
// буфера на истёкшем контексте или переполнении. Какую из готовых веток
// выберет select, решает случай, поэтому каждая проверяется шестьдесят четыре
// раза — пропуск одной ветки виден с вероятностью 1 − 2⁻⁶⁴.
func TestConnectionSkipsSeenMessageInEveryBranch(t *testing.T) {
	seen := &pb.OutgoingMessage{Id: []byte("seen"), Body: "уже отдано докачкой"}
	isSeen := func(m *pb.OutgoingMessage) bool { return string(m.GetId()) == "seen" }
	refs := []channel.Ref{privateRef(t, chanPrivate)}

	for i := range 64 {
		h := hub.New(hub.Options{BufferBytes: 300, Logger: discardLogger()})
		c := h.Add("portal", refs, 0)
		conn := newConnection(c, isSeen)
		h.Broadcast("portal", refs, seen)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		msg, _ := conn.Next(ctx)
		require.Nilf(t, msg, "прогон %d, истёкший контекст: отданное докачкой не уходит второй раз", i)

		h.Broadcast("portal", refs, seen)
		h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "переполнение"})
		require.Equalf(t, hub.ReasonOverflow, c.Reason(), "второе сообщение при буфере в одно закрывает соединение")
		msg, _ = conn.Next(t.Context())
		require.Nilf(t, msg, "прогон %d, переполнение: отданное докачкой не уходит второй раз", i)
	}
}

// Опрос, снятый восстановлением шины, не отдаёт лежащее в очереди: ответ с
// ним продвинул бы курсор клиента за конверты, потерянные за разрыв, и
// следующий опрос их бы уже не докачал (П4-07, ADR-0044).
func TestConnectionDoesNotHandOutQueuedMessageOnBusResync(t *testing.T) {
	h := hub.New(hub.Options{Logger: discardLogger()})
	refs := []channel.Ref{privateRef(t, chanPrivate)}
	_, conn := subscription(t, h, refs, 0)
	require.Equalf(t, 1, h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "после разрыва"}),
		"сообщение обязано попасть в буфер соединения")

	h.Resync()
	msg, reason := conn.Next(t.Context())

	assert.Nilf(t, msg, "лежащее в очереди после восстановления шины не отдаётся")
	assert.Equalf(t, hub.ReasonResync, reason, "причина — восстановление шины")
}

// Сообщение, пришедшее, пока опрос читал курсор ответа по таймауту, опрос
// отдаёт им самим (Ф-В7) — но только соединение, которое ещё в реестре.
// Снятое восстановлением шины лежащего в очереди не отдаёт: курсор клиента
// перешагнул бы конверты, потерянные за разрыв (ADR-0044).
func TestConnectionHandsOutArrivedMessageOnlyWhileRegistered(t *testing.T) {
	refs := []channel.Ref{privateRef(t, chanPrivate)}

	h := hub.New(hub.Options{Logger: discardLogger()})
	_, live := subscription(t, h, refs, 0)
	h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "за чтение курсора"})
	got, reason := live.arrived()
	require.NotNilf(t, got, "соединение в реестре отдаёт пришедшее за чтение курсора")
	assert.Equalf(t, hub.ReasonActive, reason, "соединение в реестре")
	assert.Equalf(t, "за чтение курсора", got.Message.GetBody(), "отдаётся пришедшее сообщение")

	h = hub.New(hub.Options{Logger: discardLogger()})
	_, resynced := subscription(t, h, refs, 0)
	h.Broadcast("portal", refs, &pb.OutgoingMessage{Body: "до разрыва шины"})
	require.Equalf(t, 1, h.Resync(), "соединение снимается восстановлением шины")
	got, reason = resynced.arrived()
	assert.Nilf(t, got, "снятое восстановлением шины лежащего в очереди не отдаёт")
	assert.Equalf(t, hub.ReasonResync, reason, "причина — восстановление шины")
}

// Вытесненное лимитом канала соединение отвечает опросу кодом 4029, даже если
// сообщение успело лечь в его очередь до вытеснения, — как Next: связь занята
// новым соединением той же пары; легшее в очередь до вытеснения не получит никто.
func TestConnectionArrivedAfterEvictionIsTooManyConnections(t *testing.T) {
	h := hub.New(hub.Options{Logger: discardLogger()})
	pair := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}
	_, old := subscription(t, h, pair, 1)
	h.Broadcast("portal", pair, &pb.OutgoingMessage{Body: "до вытеснения"})
	h.Add("portal", pair, 1)

	got, reason := old.arrived()
	assert.Nilf(t, got, "вытесненное соединение сообщения не отдаёт: клиенту важнее 4029")
	assert.Equalf(t, protocol.CodeTooManyConnections, reason.Code(), "причина несёт код 4029")
}
