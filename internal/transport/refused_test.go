package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

const refusedRecord = "публикация доверенного маршрута отвергнута"

func TestRefusedTrustedPublicationIsWarnedAndCounted(t *testing.T) {
	for _, tt := range []struct {
		name   string
		req    func(t *testing.T) *http.Request
		status int
		code   protocol.Code
		mode   string
	}{
		{"текст, неразобранный CHANNEL_ID", func(t *testing.T) *http.Request {
			return post(t, "/bitrix/pub/?CHANNEL_ID=garbage", `{"n":1}`)
		}, http.StatusOK, protocol.CodeWrongChannelID, "text"},
		{"protobuf, сообщений больше предела", func(t *testing.T) *http.Request {
			return postProto(t, binaryPublishTarget(), repeatedMessages(t, 101))
		}, http.StatusBadRequest, protocol.CodeTooManyMessages, "protobuf"},
		{"protobuf, каналов больше предела", func(t *testing.T) *http.Request {
			return postProto(t, binaryPublishTarget(), incomingBatch(outgoing(`{"n":1}`, 60, repeatedReceivers(t, 101)...)))
		}, http.StatusBadRequest, protocol.CodeTooManyChannels, "protobuf"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spy := &metricsSpy{}
			h := newFullHarness(t, withMetrics(spy))

			const attempts = 3
			for range attempts {
				resp := h.do(tt.req(t))
				require.Equalf(t, tt.status, status(t, resp), "ответ отказа — как прежде")
			}

			rec, ok := h.logs.find(refusedRecord)
			require.Truef(t, ok, "отказ доверенной публикации обязан оставлять запись, лог: %v", h.logs.all())
			assert.Equalf(t, "WARN", rec["level"], "уровень записи — warn: виден в журнале по умолчанию")
			assert.EqualValuesf(t, int(tt.code), rec["code"], "запись называет код отказа")
			assert.Equalf(t, "default", rec["tenant"], "запись называет арендатора")
			assert.Equalf(t, tt.mode, rec["mode"], "запись называет режим публикации")
			assert.Containsf(t, rec, "client", "запись называет источник")
			assert.NotEmptyf(t, rec["request_id"], "запись несёт request_id (NFR-15)")
			assert.Equalf(t, 1, h.logs.count(refusedRecord),
				"%d отказов подряд — одна запись на окно (logrepeat), лог: %v", attempts, h.logs.all())

			assert.Equalf(t, []refusal{{"default", int(tt.code)}, {"default", int(tt.code)}, {"default", int(tt.code)}},
				spy.publicationRefusals(), "метрика считает каждый отказ")
		})
	}
}

func TestRefusedUntrustedCommandStaysOnDebug(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), repeatedMessages(t, 101)))

	require.Equalf(t, http.StatusBadRequest, status(t, resp), "недоверенный батч сверх предела — 400")
	assert.Zerof(
		t,
		h.logs.count(refusedRecord),
		"отказ недоверенного — не отказ публикации портала, лог: %v",
		h.logs.all(),
	)
	assert.Emptyf(t, spy.publicationRefusals(), "счётчик отказов публикаций — только доверенный маршрут")
}
