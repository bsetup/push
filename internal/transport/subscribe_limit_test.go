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

func TestLongPollAcceptsChannelListAtLimit(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTargetRaw(signedChannels(t, testLimits().MaxChannelsPerRequest))))

	assert.Equalf(t, http.StatusNotModified, status(t, resp),
		"подписка ровно на предел каналов обязана дожить до таймаута опроса, а не получить отказ")
}

func TestWebSocketClosesChannelListBeyondLimitAfterUpgrade(t *testing.T) {
	h := newWSHarness(t)

	c, resp, err := h.dial(t, subscribeTargetWS(signedChannels(t, testLimits().MaxChannelsPerRequest+1)), nil)

	require.NoErrorf(t, err, "апгрейд обязан состояться: отказ подписки приходит уже кадром close")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	expectClose(t, c, protocol.CodeTooManyChannels)
}

func signedChannels(t *testing.T, n int) string {
	t.Helper()
	list := make([]string, n)
	for i := range list {
		list[i] = channelID(t, fmt.Sprintf("%032x", i+1))
	}
	return strings.Join(list, "/")
}
