package transport

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// wsSend отправляет клиентский кадр с батчем команд.
func wsSend(t *testing.T, c *websocket.Conn, batch *pb.RequestBatch) {
	t.Helper()
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч запроса обязан кодироваться")
	wsWrite(t, c, websocket.MessageBinary, raw)
}

// wsWrite отправляет произвольный кадр.
func wsWrite(t *testing.T, c *websocket.Conn, typ websocket.MessageType, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	require.NoErrorf(t, c.Write(ctx, typ, data), "кадр клиента обязан отправляться")
}

// clientTarget — путь апгрейда соединения браузерного клиента: приватный канал
// с публичной частью и подписью пары (FR-06). Из публичной части сервер берёт
// Sender.id публикаций этого соединения (FR-12).
func clientTarget(t *testing.T, query ...string) string {
	t.Helper()
	return subscribeTargetWS(channelPair(t, chanPrivate, chanPublic), query...)
}

// Публикация кадром WebSocket приёмом не подтверждается вовсе: close(200)
// оригинала стоит под условием type === "httprequest" (application.js:376-379),
// а отправитель проставляется сервером — CLIENT с публичным каналом соединения
// (FR-12).
func TestWebSocketPublishesWithoutAcknowledgement(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))))

	// Первый же кадр — само сообщение: издатель подписан на тот канал, в
	// который публикует, и подтверждения приёма перед ним нет.
	batch := wsBatch(t, c)
	require.Lenf(t, batch.GetResponses(), 1, "первым кадром приходит опубликованное сообщение")
	msgs := batch.GetResponses()[0].GetOutgoingMessages().GetMessages()
	require.Lenf(t, msgs, 1, "сообщение ровно одно")
	assert.Equalf(t, `{"n":1}`, msgs[0].GetBody(), "тело доходит как есть")
	assert.Equalf(t, pb.SenderType_CLIENT, msgs[0].GetSender().GetType(),
		"кадр WebSocket недоверен: отправитель — CLIENT")
	assert.Equalf(t, idBytes(t, chanPublic), msgs[0].GetSender().GetId(),
		"Sender.id — публичный канал самого соединения, а не значение из запроса")
}

// Команда с ответом отвечает кадром ResponseBatch через того же писателя, что и
// доставка: у оригинала getChannelStats зовёт connection.send (application.js:563-569).
func TestWebSocketAnswersChannelStats(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}))

	stats := wsBatch(t, c).GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 1, "на один запрошенный канал — одна запись статистики")
	assert.Equalf(t, idBytes(t, chanPublic), stats[0].GetId(), "запись отвечает про запрошенный канал")
	assert.Truef(t, stats[0].GetIsOnline(), "канал собственного соединения обязан быть в сети")
}

// Отказ разбора или модели доверия закрывает соединение прикладным кодом:
// processClientRequest оригинала на каждой ветке зовёт connection.close(код)
// (application.js:301-357, docs/compatibility.md §5.2).
func TestWebSocketClosesOnRejectedCommand(t *testing.T) {
	tests := []struct {
		name  string
		batch *pb.RequestBatch
		code  protocol.Code
	}{
		{name: "батч пуст", batch: &pb.RequestBatch{}, code: protocol.CodeWrongRequestData},
		{
			name:  "команда не заполнена",
			batch: &pb.RequestBatch{Requests: []*pb.Request{{}}},
			code:  protocol.CodeWrongRequestData,
		},
		{name: "serverStats недоверенному запрещён", batch: serverStatsBatch(), code: protocol.CodeCommandNotAllowed},
		{
			name:  "приватный канал-получатель",
			batch: incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate))),
			code:  protocol.CodePrivateChannelNotAllowed,
		},
		{
			name:  "публичный канал без подписи",
			batch: incomingBatch(outgoing(`{"n":1}`, 3600, &pb.Receiver{Id: idBytes(t, chanPublic)})),
			code:  protocol.CodeInvalidChannelSignature,
		},
		{
			// Подпись у недоверенного проверяется раньше длины
			// идентификатора, как у оригинала (application.js:441-470).
			name:  "идентификатор канала не 16 байт без подписи",
			batch: incomingBatch(outgoing(`{"n":1}`, 3600, &pb.Receiver{Id: []byte{1, 2, 3}})),
			code:  protocol.CodeInvalidChannelSignature,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newWSHarness(t)
			c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
			h.awaitSubscribed(t, 1)

			wsSend(t, c, tt.batch)

			expectClose(t, c, tt.code)
		})
	}
}

// Неразбираемый кадр — 4013: то же, что даёт getRequestFromBuffer оригинала на
// исключении декодера (application.js:511-534).
func TestWebSocketClosesOnUndecodableFrame(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageBinary, []byte{0xff, 0xff, 0xff})

	expectClose(t, c, protocol.CodeWrongRequestData)
}

// Соединение без публичной части публиковать не может: 4012, и этот отказ
// проверяется на каждом кадре, а не при апгрейде — подписке публичный канал не
// нужен (application.js:304-318, docs/compatibility.md §4.3).
func TestWebSocketRequiresPublicChannelToPublish(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))))

	expectClose(t, c, protocol.CodePublicChannelIDRequired)
}

// Публичный канал соединения проверяется раньше разбора кадра: у оригинала
// 4012 стоит до RequestBatch.decode (application.js:304-327), и неразбираемый
// кадр соединения без публичной части закрывается 4012, а не 4013 (П2-04).
func TestWebSocketPublicChannelOutranksFrameDecoding(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageBinary, []byte{0xff, 0xff, 0xff})

	expectClose(t, c, protocol.CodePublicChannelIDRequired)
}

// Вне binaryMode кадры клиента не обрабатываются вовсе: обработчик "message"
// оригинал подключает только в бинарном режиме (websocket.js:23-26). Соединение
// при этом остаётся живым и продолжает доставлять.
func TestWebSocketIgnoresClientFramesInTextMode(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageText, []byte("что угодно"))
	h.publishFast(t, chanPrivate, `{"n":1}`)

	require.NotEmptyf(t, wsFrames(t, c), "соединение обязано остаться живым и доставлять")
	// Читатель и писатель — разные горутины, поэтому запись в журнале
	// дожидаются, а не проверяют вслед за кадром.
	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("кадр клиента вне binaryMode не обрабатывается")
		return ok
	}, wsWait, time.Millisecond, "молчаливо выброшенных кадров быть не должно (NFR-13): %v", h.logs.all())
}

// Отказ сервера уходит кодом закрытия 1000: значения ниже 1000 в кадре закрытия
// недопустимы и поднимаются (FR-18). Текстовой причины у такого закрытия нет —
// её нет и у getStatusText оригинала при пустом reason (FR-25).
func TestWebSocketRaisesServerFailureToNormalClosure(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) {
		o.Store = &brokenStore{Store: memory.NewStore(memory.StoreOptions{})}
		o.Core = newCore(o)
	})
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	// Батч смешанного состава: ответ по нему предусмотрен, но исполнение
	// отказывает на выдаче mid — кода протокола у такого отказа нет.
	wsSend(t, c, &pb.RequestBatch{Requests: append(
		incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))).GetRequests(),
		statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}).GetRequests()...,
	)})

	expectClose(t, c, protocol.Code(http.StatusInternalServerError))
}

// Предел кадра — тот же max_payload, что и у тела HTTP-запроса (FR-20,
// docs/compatibility.md §8.1). Превышение закрывает соединение кодом 1009: его
// ставит сама библиотека, прикладного кода у этого отказа нет.
func TestWebSocketFrameLimitIsMaxPayload(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) { o.Limits.MaxPayload = 1024 })
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageBinary, make([]byte, 4096))

	_, _, err := read(t, c)
	require.Errorf(t, err, "кадр сверх предела обязан закрывать соединение")
	assert.Equalf(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err),
		"кадр сверх max_payload закрывается кодом 1009: %v", err)
}
