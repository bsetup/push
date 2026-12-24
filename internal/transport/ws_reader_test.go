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

func wsSend(t *testing.T, c *websocket.Conn, batch *pb.RequestBatch) {
	t.Helper()
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч запроса обязан кодироваться")
	wsWrite(t, c, websocket.MessageBinary, raw)
}

func wsWrite(t *testing.T, c *websocket.Conn, typ websocket.MessageType, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	require.NoErrorf(t, c.Write(ctx, typ, data), "кадр клиента обязан отправляться")
}

func clientTarget(t *testing.T, query ...string) string {
	t.Helper()
	return subscribeTargetWS(channelPair(t, chanPrivate, chanPublic), query...)
}

func TestWebSocketPublishesWithoutAcknowledgement(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))))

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

func TestWebSocketClosesOnUndecodableFrame(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageBinary, []byte{0xff, 0xff, 0xff})

	expectClose(t, c, protocol.CodeWrongRequestData)
}

func TestWebSocketRequiresPublicChannelToPublish(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsSend(t, c, incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))))

	expectClose(t, c, protocol.CodePublicChannelIDRequired)
}

func TestWebSocketPublicChannelOutranksFrameDecoding(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageBinary, []byte{0xff, 0xff, 0xff})

	expectClose(t, c, protocol.CodePublicChannelIDRequired)
}

func TestWebSocketIgnoresClientFramesInTextMode(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))
	h.awaitSubscribed(t, 1)

	wsWrite(t, c, websocket.MessageText, []byte("что угодно"))
	h.publishFast(t, chanPrivate, `{"n":1}`)

	require.NotEmptyf(t, wsFrames(t, c), "соединение обязано остаться живым и доставлять")
	// Читатель пишет журнал независимо от доставки кадра писателем.
	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("кадр клиента вне binaryMode не обрабатывается")
		return ok
	}, wsWait, time.Millisecond, "молчаливо выброшенных кадров быть не должно (NFR-13): %v", h.logs.all())
}

func TestWebSocketRaisesServerFailureToNormalClosure(t *testing.T) {
	h := newWSHarness(t, func(o *tuning) {
		o.Store = &brokenStore{Store: memory.NewStore(memory.StoreOptions{})}
		o.Core = newCore(o)
	})
	c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
	h.awaitSubscribed(t, 1)

	// Смешанный батч требует ответ, но выдача mid завершается ошибкой.
	wsSend(t, c, &pb.RequestBatch{Requests: append(
		incomingBatch(outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))).GetRequests(),
		statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)}).GetRequests()...,
	)})

	expectClose(t, c, protocol.Code(http.StatusInternalServerError))
}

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
