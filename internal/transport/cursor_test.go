package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// zeroCursor — mid из 26 нулей. Он проходит регулярку ^[0-9]{26}$ и остаётся
// курсором, как любой другой mid (connection.js:53-54): докачка идёт с начала
// истории, а на таймауте тот же mid возвращается в Last-Message-Id
// (polling.js:96-102).
var zeroCursor = strings.Repeat("0", 26)

// Нулевой курсор докачивает историю канала с начала: накопленное отдаётся
// немедленно, как по любому курсору (FR-14).
func TestZeroCursorReadsHistoryFromTheBeginning(t *testing.T) {
	h := newFullHarness(t)
	h.publish(t, chanPrivate, `{"n":1}`, 3600)
	last := h.publish(t, chanPrivate, `{"n":2}`, 3600)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+zeroCursor)))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "нулевой курсор — курсор: накопленное отдаётся сразу")
	frames, err := protocol.DecodeLegacy(body(t, resp))
	require.NoErrorf(t, err, "ответ — легаси-поток")
	require.Lenf(t, frames, 2, "докачка с начала истории отдаёт оба сообщения")
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"), "курсор следующего запроса — последнее отданное")
}

// На таймауте нулевой курсор возвращается как есть, 26 нулями, как любой
// курсор: хранилище повторно не опрашивается (FR-14).
func TestZeroCursorIsEchoedOnTimeout(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+zeroCursor)))
	defer func() { require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается") }()

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "истории нет — ждём до таймаута")
	assert.Equalf(t, zeroCursor, resp.Header.Get("Last-Message-Id"), "на таймауте возвращается переданный курсор")
}

// WebSocket с нулевым курсором получает докачку с начала истории так же, как
// long-polling (application.js:132-157).
func TestWebSocketZeroCursorReadsHistoryFromTheBeginning(t *testing.T) {
	h := newWSHarness(t)
	h.publish(t, chanPrivate, `{"n":1}`, 3600)
	h.publish(t, chanPrivate, `{"n":2}`, 3600)

	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true", "mid="+zeroCursor))

	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`}, batchBodies(wsBatch(t, c)),
		"нулевой курсор докачивает всю историю канала")
}
