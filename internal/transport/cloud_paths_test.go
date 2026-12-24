package transport

import (
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

const cloudSubscription = "?CHANNEL_ID=" + chanPrivate + "." + sigChannelA + "&clientId=" + cloudClientA

func TestCloudPathsStartAtRoot(t *testing.T) {
	ws := newWSHarness(t, cloudProcess(t, cloudPortals))
	_, resp, err := ws.dial(t, "/subws/"+cloudSubscription, nil)
	require.NoErrorf(t, err, "апгрейд на /subws/ обязан проходить")
	assert.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд на корневой путь — 101")

	h := newFullHarness(t, cloudProcess(t, cloudPortals))
	for _, target := range []string{"/subws/x" + cloudSubscription, "/sub/" + cloudSubscription} {
		got := exchange(t, h.handler, upgradeRequest(http.MethodGet, target, "websocket", "Upgrade"))
		assert.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "апгрейд на %s — отказ рукопожатия", target)
		assert.Equalf(t, "Bad Request", got.body, "тело отказа — как у abortHandshake библиотеки ws")
	}

	poll := h.do(get(t, "/subws/"+cloudSubscription))
	assert.Equalf(t, http.StatusNotModified, status(t, poll), "GET /subws/ без апгрейда — long-polling по таймауту")
	assert.Equalf(t, headerLastMessageID, poll.Header.Get(headerExposeHeaders), "ответ long-polling открывает курсор")

	preflight := h.do(optionsRequest(t, "/subws/"))
	assert.Equalf(t, http.StatusOK, status(t, preflight), "OPTIONS /subws/ — preflight")
	assert.Equalf(t, "POST, GET, DELETE, OPTIONS", preflight.Header.Get("Access-Control-Allow-Methods"),
		"отвечает preflight маршрута sub")

	for _, target := range []string{"/bitrix/sub/" + cloudSubscription, "/bitrix/pub/?clientId=" + cloudClientA} {
		assert.Equalf(t, http.StatusNotFound, status(t, h.do(get(t, target))), "%s облачному процессу не принадлежит", target)
	}
}

func TestCloudPrefixCarriesSubscriptionAndPublication(t *testing.T) {
	h := newWSHarness(t, cloudProcess(t, cloudPortals))

	c, resp, err := h.dial(t, "/portal-a/subws/"+cloudSubscription, nil)
	require.NoErrorf(t, err, "апгрейд по префиксу обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд по префиксу — 101")
	h.awaitSubscribed(t, 1)

	pub := h.do(cloudText(t, "/portal-a", cloudClientA, sigCheckerA))
	require.Equalf(t, http.StatusOK, status(t, pub), "подписанная публикация по префиксу — 200")

	got := wsFrames(t, c)
	require.Lenf(t, got, 1, "подписчик арендатора префикса получает публикацию")
	assert.Equalf(t, checkerBody, got[0].Text, "тело доходит тем же, каким пришло")
}

func TestCloudPrefixLongPolling(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))

	resp := h.do(get(t, "/portal-a/subws/"+cloudSubscription))

	assert.Equalf(t, http.StatusNotModified, status(t, resp), "long-polling по префиксу отвечает по таймауту")
}

// Подписи пары и публичного получателя посчитаны openssl для portal-a.
const (
	sigPairA   = "fe3e21e6de3760fb37c89ab9ab649573b909c281"
	sigPublicA = "74d81daf04319f83e2bfca7b6cdf16eefa70f5f5"
)

func TestCloudBrowserRestFindsTenantByPrefix(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))
	sig, err := hex.DecodeString(sigPublicA)
	require.NoErrorf(t, err, "подпись теста — hex")
	frame := statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: sig})
	target := "/rest/?CHANNEL_ID=" + chanPrivate + ":" + chanPublic + "." + sigPairA
	const hostOfB = "portal-b.example"

	prefixed := postProto(t, "/portal-a"+target, frame)
	prefixed.Host = hostOfB
	resp := h.do(prefixed)
	raw := body(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "/rest/ по префиксу обслуживается, тело: %q", raw)
	batch := &pb.ResponseBatch{}
	require.NoErrorf(t, protocol.DecodeFrame([]byte(raw), batch), "ответ — кадр ResponseBatch")
	assert.NotNilf(t, batch.GetResponses()[0].GetChannelStats(), "ответ — channelStats")

	bare := postProto(t, target, frame)
	bare.Host = hostOfB
	assert.Equalf(t, "4012: Public Channel Id is Required.", body(t, h.do(bare)),
		"без префикса запрос достаётся арендатору Host, и подпись portal-a не сходится")
}
