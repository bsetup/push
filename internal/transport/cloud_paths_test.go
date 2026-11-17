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

// Пути облачного процесса по умолчанию — от корня, как их строит портал:
// https://<shared_server_address>/pub/, wss://…/subws/, https://…/rest/
// (ADR-0076, п. 4); с префиксом /<id>/ — тот же набор под ним (ADR-0078).
// Подписка браузера и в WebSocket, и в long-polling идёт на /subws/: адрес
// long-polling облачного портала — тоже /subws/ (sharedserver/config.php:14,
// getLongPollingUrl).

// cloudSubscription — CHANNEL_ID приватного канала portal-a с подписью
// схемы №1 ключом portal-a (sigChannelA) и clientId портала.
const cloudSubscription = "?CHANNEL_ID=" + chanPrivate + "." + sigChannelA + "&clientId=" + cloudClientA

// По умолчанию: апгрейд на /subws/ — 101, мимо точного пути (/subws/x, путь
// long-polling /sub/) — отказ рукопожатия; GET /subws/ без апгрейда —
// long-polling, OPTIONS — preflight; пути /bitrix/… облачному процессу не
// принадлежат.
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

// С префиксом shared_server_address = <хост>/portal-a: подписка WebSocket
// /portal-a/subws/?clientId=… — 101 и получает подписанную публикацию
// /portal-a/pub/?clientId=…&signature=…, отправленную по тому же префиксу.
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

// Long-polling по префиксу — на тот же /portal-a/subws/, с clientId портала:
// ответ по таймауту.
func TestCloudPrefixLongPolling(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))

	resp := h.do(get(t, "/portal-a/subws/"+cloudSubscription))

	assert.Equalf(t, http.StatusNotModified, status(t, resp), "long-polling по префиксу отвечает по таймауту")
}

// Подписи /rest/ ключом portal-a — пара private:public (схема №2) и публичный
// получатель (схема №3):
//
//	printf %s aa000000000000000000000000000001:bb000000000000000000000000000002 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
//	printf %s public:bb000000000000000000000000000002 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
const (
	sigPairA   = "fe3e21e6de3760fb37c89ab9ab649573b909c281"
	sigPublicA = "74d81daf04319f83e2bfca7b6cdf16eefa70f5f5"
)

// Браузерный /rest/ облачного портала идёт без clientId (connector.js:465-484)
// и находит арендатора по префиксу — и раньше Host: Host portal-b.example называет
// portal-b, но префикс portal-a побеждает, и подписи portal-a сходятся. Без
// префикса тот же запрос достаётся portal-b, его ключ подписи пары не
// принимает — 4012, как у любой беды с CHANNEL_ID на /rest/.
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
