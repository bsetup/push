package transport

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Предел числа каналов в CHANNEL_ID подписки (П3-06, ADR-0037) на обоих
// транспортах подписки: решает ядро, а транспорт обязан донести отказ той
// формой, какая у него принята, — статусом HTTP у long-polling и кадром
// закрытия у WebSocket.

// Long-polling: список длиннее max_channels_per_request — 400 с телом 4018, как
// у любого отказа подписки (FR-25), и с заголовком курсора, принадлежащим всем
// ответам маршрута.
func TestLongPollRejectsChannelListBeyondLimit(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTargetRaw(signedChannels(t, testLimits().MaxChannelsPerRequest+1))))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4018 отображается в HTTP 400")
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"заголовок принадлежит всем ответам маршрута подписки, включая этот отказ")
	assert.Equalf(t, "4018: Request exceeded the maximum number of channels.", body(t, resp),
		"тело отказа — «<код>: <текст>» дословно (FR-25)")
	assert.Zerof(t, h.core.Hub().Channels(), "отвергнутая подписка не оставляет записей в реестре")
}

// Ровно max_channels_per_request каналов — обычный опрос: граница
// включительная, и отказа нет.
func TestLongPollAcceptsChannelListAtLimit(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTargetRaw(signedChannels(t, testLimits().MaxChannelsPerRequest))))

	assert.Equalf(t, http.StatusNotModified, status(t, resp),
		"подписка ровно на предел каналов обязана дожить до таймаута опроса, а не получить отказ")
}

// WebSocket: апгрейд состоялся, отказ приходит кадром закрытия 4018 — тем же
// путём, что 4010 и 4011: проверки подписки идут уже на установленном
// соединении, как addToAdapter оригинала (docs/compatibility.md §8.1).
func TestWebSocketClosesChannelListBeyondLimitAfterUpgrade(t *testing.T) {
	h := newWSHarness(t)

	c, resp, err := h.dial(t, subscribeTargetWS(signedChannels(t, testLimits().MaxChannelsPerRequest+1)), nil)

	require.NoErrorf(t, err, "апгрейд обязан состояться: отказ подписки приходит уже кадром close")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	expectClose(t, c, protocol.CodeTooManyChannels)
}

// signedChannels — значение CHANNEL_ID из n разных приватных каналов с
// подписью схемы №1.
func signedChannels(t *testing.T, n int) string {
	t.Helper()
	list := make([]string, n)
	for i := range list {
		list[i] = channelID(t, fmt.Sprintf("%032x", i+1))
	}
	return strings.Join(list, "/")
}
