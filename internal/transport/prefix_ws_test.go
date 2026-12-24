package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrefixWebSocketBelongsToTenantOfPrefix(t *testing.T) {
	h := newWSHarness(t, prefixTenants(t))

	c, resp, err := h.dial(t, "/portal-a"+wsTarget(t, chanPrivate), nil)
	require.NoErrorf(t, err, "апгрейд по префиксу на точный путь обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд по префиксу отвечает 101")
	h.awaitSubscribed(t, 1)

	pub := h.do(post(t, "/portal-a"+publishTarget(chanPrivate), `{"n":1}`))
	require.Equalf(t, http.StatusOK, status(t, pub), "публикация по префиксу принимается")

	got := wsFrames(t, c)
	require.Lenf(t, got, 1, "соединение арендатора префикса получает его публикацию")
	assert.Equalf(t, `{"n":1}`, got[0].Text, "тело доходит тем же, каким пришло")
}

func TestPrefixUpgradeIsExactOnRemainder(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))
	query := "?CHANNEL_ID=" + channelID(t, chanPrivate)

	for _, target := range []string{
		"/portal-a/bitrix/subws/x" + query,
		"/portal-x/bitrix/subws/" + query,
		"/portal-a/bitrix/sub/" + query,
		"/portal-a" + query,
		"/portal-a/" + query,
		"/portal-a/portal-b/bitrix/subws/" + query,
		"/Portal-A/bitrix/subws/" + query,
	} {
		t.Run(target, func(t *testing.T) {
			got := exchange(t, h.handler, upgradeRequest(http.MethodGet, target, "websocket", "Upgrade"))

			assert.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "апгрейд на %s — отказ рукопожатия", target)
			assert.Equalf(t, "Bad Request", got.body, "тело — как у abortHandshake библиотеки ws")
			assert.Equalf(t, "text/html", got.resp.Header.Get("Content-Type"), "тип тела — как у abortHandshake")
		})
	}
}

func TestPrefixUpgradeRefusalRecordsOriginalPath(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))

	got := exchange(t, h.handler, upgradeRequest(http.MethodGet, "/portal-a/bitrix/subws/x", "websocket", "Upgrade"))
	require.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "апгрейд мимо пути отвергается")

	rec, found := h.logs.find("апгрейд WebSocket отклонён")
	require.Truef(t, found, "отказ обязан оставлять запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, "/portal-a/bitrix/subws/x", rec["path"], "запись называет путь с префиксом: %v", rec)
}

func TestPrefixUpgradeRefusalClipsLongPath(t *testing.T) {
	h := newFullHarness(t, prefixTenants(t))
	target := "/portal-a/bitrix/subws/" + strings.Repeat("x", 2*maxLoggedPath)

	got := exchange(t, h.handler, upgradeRequest(http.MethodGet, target, "websocket", "Upgrade"))
	require.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "апгрейд мимо пути отвергается")

	rec, found := h.logs.find("апгрейд WebSocket отклонён")
	require.Truef(t, found, "отказ обязан оставлять запись в журнале, лог: %v", h.logs.all())
	path, _ := rec["path"].(string)
	assert.Equalf(t, target[:maxLoggedPath], path, "путь записи — начало исходного, не длиннее %d байт", maxLoggedPath)
}

func TestDisabledTenantByPrefixRefusesWebSocket(t *testing.T) {
	h := newWSHarness(t, prefixTenants(t))

	c, resp, err := h.dial(t, "/portal-off"+wsTarget(t, chanPrivate), nil)

	require.Errorf(t, err, "апгрейд к отключённому арендатору не должен состояться")
	require.Nilf(t, c, "соединения нет")
	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4036 отображается в HTTP 400")
	assert.Equalf(t, "4036: Wrong Client Id.", body(t, resp), "арендатор префикса отключён")
}
