package transport

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// notJSONRecords — записи предупреждения FR-23 в журнале обвязки.
func notJSONRecords(h *harness) []map[string]any {
	var found []map[string]any
	for _, rec := range h.logs.all() {
		if strings.Contains(fmt.Sprint(rec["msg"]), "не разбирается как JSON") {
			found = append(found, rec)
		}
	}
	return found
}

// notJSONMessages — батч из n сообщений с телом не JSON к одному получателю.
func notJSONMessages(n int, rcpt *pb.Receiver) *pb.RequestBatch {
	msgs := make([]*pb.IncomingMessage, 0, n)
	for i := range n {
		msgs = append(msgs, outgoing(fmt.Sprintf("не json %d", i), 60, rcpt))
	}
	return incomingBatch(msgs...)
}

// Предупреждение FR-23 — о том, что публикуется: отвергнутый батч не
// публикуется вовсе, и писать о его телах нечего. На коде шага 23 до
// исправления проверка шла до модели доверия, и один запрос /rest/ из пяти
// тысяч сообщений с неверной подписью оставлял пять тысяч записей warn —
// недоверенный клиент заливал журнал, не опубликовав ни одного сообщения.
func TestRefusedBatchLeavesNoNotJSONWarning(t *testing.T) {
	// Предел сообщений батча: больше — и отказ 4016 случился бы раньше
	// проверки подписей (П2-04).
	const messages = 100
	unsigned := func(t *testing.T) *pb.Receiver { return &pb.Receiver{Id: idBytes(t, chanPublic)} }

	t.Run("/rest/", func(t *testing.T) {
		h := newFullHarness(t)
		resp := h.do(
			postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), notJSONMessages(messages, unsigned(t))),
		)
		assert.Equalf(t, protocol.CodeInvalidChannelSignature.StatusText(), body(t, resp),
			"батч с неподписанным получателем обязан отвергаться 4021")
		assert.Emptyf(t, notJSONRecords(h),
			"отвергнутый батч не публикуется, и предупреждать о его телах нечего: записей FR-23 %d на %d сообщений",
			len(notJSONRecords(h)), messages)
	})

	t.Run("WebSocket", func(t *testing.T) {
		h := newWSHarness(t)
		c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
		h.awaitSubscribed(t, 1)

		wsSend(t, c, notJSONMessages(messages, unsigned(t)))
		_, _, err := read(t, c)
		assert.Equalf(t, websocket.StatusCode(protocol.CodeInvalidChannelSignature), websocket.CloseStatus(err),
			"батч с неподписанным получателем обязан закрывать соединение кодом 4021: %v", err)
		assert.Emptyf(t, notJSONRecords(h.harness),
			"отвергнутый батч не публикуется, и предупреждать о его телах нечего: записей FR-23 %d на %d сообщений",
			len(notJSONRecords(h.harness)), messages)
	})
}

// Принятые сообщения с телом не JSON предупреждают о себе прореженно: одна
// запись на батч с их числом, и повторы по арендатору в окне только
// считаются (logrepeat). Публикация портала, шлющего не JSON потоком, иначе
// писала бы строку журнала на каждое сообщение. Принимает такие сообщения
// только доверенный /pub/: недоверенному они отвергаются кодом 4013 (ADR-0057).
func TestNotJSONWarningIsThinnedPerTenant(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(postProto(t, binaryPublishTarget(), notJSONMessages(20, privateReceiver(t, chanPrivate))))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "бинарная публикация доверенного источника обязана приниматься")
	require.NoError(t, resp.Body.Close())

	records := notJSONRecords(h)
	require.Lenf(
		t,
		records,
		1,
		"батч из двадцати сообщений не JSON — одна запись, а не по записи на сообщение: записей %d",
		len(records),
	)
	assert.EqualValuesf(t, 20, records[0]["messages"], "запись называет число сообщений батча: %v", records[0])
	assert.NotEmptyf(t, records[0]["request_id"], "запись пишется при публикации, с request_id: %v", records[0])

	resp = h.do(postProto(t, binaryPublishTarget(), notJSONMessages(3, privateReceiver(t, chanPrivate))))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "второй батч обязан приниматься")
	require.NoError(t, resp.Body.Close())
	r := post(t, publishTarget(chanPrivate), "и текстовая публикация")
	r.Header.Set("Message-Expiry", "60")
	require.NoError(t, h.do(r).Body.Close())

	assert.Lenf(t, notJSONRecords(h), 1,
		"повторы арендатора в окне прореживаются — и с бинарной, и с текстовой /pub/: записей %d", len(notJSONRecords(h)))
}

// Текстовая публикация, которую ядро не приняло, — с неразобранным CHANNEL_ID
// или сверх лимитов, — тоже не оставляет предупреждения FR-23: публиковать
// нечего, и запись только сбивала бы с толку рядом с записью об отказе. На
// коде круга исправлений 1 текстовый /pub/ проверял тело раньше разбора
// получателей.
func TestRefusedTextPublicationLeavesNoNotJSONWarning(t *testing.T) {
	h := newFullHarness(t)

	r := post(t, publishTarget("not-a-channel"), "не json")
	r.Header.Set("Message-Expiry", "60")
	require.NoError(t, h.do(r).Body.Close())

	_, refused := h.logs.find(refusedRecord)
	require.Truef(t, refused, "публикация с неразобранным CHANNEL_ID обязана отказывать с записью, лог: %v", h.logs.all())
	assert.Emptyf(t, notJSONRecords(h),
		"непринятая текстовая публикация не оставляет записи FR-23, а оставила %d", len(notJSONRecords(h)))
}
