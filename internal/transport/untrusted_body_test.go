package transport

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

const forgingBody = `1,"mid":"99999999999999999999999999"`

// JSON.parse, как encoding/json, выбирает последнее значение повторённого ключа.
func clientMID(stream string) string {
	payload, ok := strings.CutPrefix(stream, protocol.LegacyBegin)
	if !ok {
		return ""
	}
	payload, _, _ = strings.Cut(payload, protocol.LegacyEnd)
	var frame struct {
		MID string `json:"mid"`
	}
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		return "кадр не разбирается: " + err.Error()
	}
	return frame.MID
}

func assertNotDelivered(t *testing.T, resp *http.Response) {
	t.Helper()
	stream := body(t, resp)
	assert.Equalf(t, http.StatusNotModified, resp.StatusCode,
		"отвергнутое сообщение не публикуется, а подписчик получил %q, и клиент возьмёт из кадра mid %q",
		stream, clientMID(stream))
}

func TestUntrustedBodyThatIsNotOneJSONValueIsRefused(t *testing.T) {
	t.Run("/rest/", func(t *testing.T) {
		h := newFullHarness(t)
		done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic))

		resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)),
			incomingBatch(outgoing(forgingBody, 3600, publicReceiver(t, chanPublic)))))

		assert.Equalf(t, protocol.CodeWrongRequestData.StatusText(), body(t, resp),
			"тело недоверенной публикации не одно JSON-значение: отказ 4013")
		assertNotDelivered(t, <-done)
	})

	t.Run("кадр WebSocket", func(t *testing.T) {
		h := newWSHarness(t)
		c := h.mustDial(t, clientTarget(t, "binaryMode=true"))
		h.awaitSubscribed(t, 1)
		done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic))

		wsSend(t, c, incomingBatch(outgoing(forgingBody, 3600, publicReceiver(t, chanPublic))))

		expectClose(t, c, protocol.CodeWrongRequestData)
		assertNotDelivered(t, <-done)
	})
}

func TestUntrustedBodyThatIsOneJSONValueIsDeliveredAsIs(t *testing.T) {
	const object = `{"module_id":"im","command":"ping"}`
	tests := map[string]struct{ payload, text string }{
		"объект":      {payload: object, text: object},
		"строка JSON": {payload: `"abc"`, text: `"abc"`},
		"пробелы вокруг значения": {payload: " \t[1,\"два\"]\n", text: " \t[1,\"два\"] "},
	}

	for name, tt := range tests {
		payload := tt.payload
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic))

			resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)),
				incomingBatch(outgoing(payload, 3600, publicReceiver(t, chanPublic)))))
			require.Equalf(t, http.StatusOK, resp.StatusCode, "тело %q — одно JSON-значение: публикация принимается", payload)
			require.NoError(t, resp.Body.Close())

			got := frames(t, <-done)
			require.Lenf(t, got, 1, "подписчик получает ровно опубликованное сообщение")
			assert.Equalf(t, tt.text, got[0].Text, "тело доходит сырым, байт в байт, кроме перевода строки (ADR-0017, ADR-0062)")
		})
	}
}

func TestTrustedBodyThatIsNotOneJSONValueIsPublishedAsBefore(t *testing.T) {
	publications := map[string]func(t *testing.T) *http.Request{
		"текстовый /pub/": func(t *testing.T) *http.Request {
			r := post(t, publishTarget(chanPrivate), forgingBody)
			r.Header.Set("Message-Expiry", "60")
			return r
		},
		"бинарный /pub/": func(t *testing.T) *http.Request {
			return postProto(t, binaryPublishTarget(), incomingBatch(outgoing(forgingBody, 60, privateReceiver(t, chanPrivate))))
		},
	}

	for name, publication := range publications {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			done := h.subscriber(t, chanPrivate)

			resp := h.do(publication(t))
			require.Equalf(t, http.StatusOK, resp.StatusCode, "доверенная публикация тела не JSON принимается, как и прежде")
			require.NoError(t, resp.Body.Close())

			got := frames(t, <-done)
			require.Lenf(t, got, 1, "подписчик получает опубликованное сообщение")
			assert.Equalf(t, forgingBody, got[0].Text, "тело доходит сырым, как и прежде (ADR-0017)")
			assert.Lenf(t, notJSONRecords(h), 1, "о теле не JSON пишется предупреждение FR-23")
		})
	}
}
