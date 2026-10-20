package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// upgradeRequest — запрос апгрейда байтами: метод, путь, Upgrade и
// Connection задаёт случай, ключ и версия — правильные.
func upgradeRequest(method, target, upgrade, connection string) string {
	return method + " " + target + " HTTP/1.1\r\nHost: portal.example\r\n" +
		"Upgrade: " + upgrade + "\r\nConnection: " + connection + "\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
}

// На слушателе с маршрутом sub любой запрос, который Node считает апгрейдом
// (есть Upgrade и «upgrade» среди токенов Connection), оригинал отдаёт
// ws.Server.handleUpgrade (server.js:72-98), и тот отказывает сырым ответом
// abortHandshake всему, кроме GET с Upgrade: websocket ровно на свой путь
// (websocket-server.js:241-268): «400 Bad Request» мимо пути, 405 «Invalid
// HTTP method» на чужой метод, 400 «Invalid Upgrade header» на чужой протокол
// — text/html, Connection: close, без CORS. Апгрейд мимо пути WebSocket не
// уходит в long-polling (аудит П2-03, вектор smoke.py №11).
func TestUpgradeOnSubListenerIsRefusedLikeWS(t *testing.T) {
	h := newFullHarness(t)
	query := "?CHANNEL_ID=" + channelID(t, chanPrivate)

	for _, tt := range []struct {
		name, method, target, upgrade string
		status                        int
		text                          string
	}{
		{"путь с суффиксом", http.MethodGet, "/bitrix/subws/x" + query, "websocket", http.StatusBadRequest, "Bad Request"},
		{"путь long-polling", http.MethodGet, "/bitrix/sub/" + query, "websocket", http.StatusBadRequest, "Bad Request"},
		{"путь другого маршрута", http.MethodGet, "/bitrix/pub/" + query, "websocket", http.StatusBadRequest, "Bad Request"},
		{"путь без маршрута", http.MethodGet, "/nowhere/", "websocket", http.StatusBadRequest, "Bad Request"},
		{"чужой метод", http.MethodPost, "/bitrix/subws/" + query, "websocket", http.StatusMethodNotAllowed, "Invalid HTTP method"},
		{"чужой протокол", http.MethodGet, "/bitrix/subws/" + query, "h2c", http.StatusBadRequest, "Invalid Upgrade header"},
		{"чужой протокол мимо пути", http.MethodGet, "/bitrix/sub/" + query, "h2c", http.StatusBadRequest, "Invalid Upgrade header"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := exchange(t, h.handler, upgradeRequest(tt.method, tt.target, tt.upgrade, "Upgrade"))

			assert.Equalf(t, tt.status, got.resp.StatusCode, "%s %s с Upgrade: %s", tt.method, tt.target, tt.upgrade)
			assert.Equalf(t, tt.text, got.body, "тело — как у abortHandshake библиотеки ws")
			assert.Equalf(t, "text/html", got.resp.Header.Get("Content-Type"), "тип тела — как у abortHandshake")
			assert.Emptyf(t, got.resp.Header.Get("Access-Control-Allow-Origin"), "сырой отказ рукопожатия без CORS")
			assert.Truef(t, got.closed(), "после отказа рукопожатия соединение закрыто")
		})
	}
}

// Токен «upgrade» в Connection может стоять не первым и с пробелом после
// запятой — так его пишут прокси и браузеры («keep-alive, Upgrade»), и Node
// считает такой запрос апгрейдом.
func TestUpgradeTokenIsFoundAnywhereInConnection(t *testing.T) {
	h := newFullHarness(t)

	got := exchange(t, h.handler, upgradeRequest(http.MethodGet, wsTarget(t, chanPrivate), "websocket", "keep-alive, Upgrade"))

	assert.Equalf(t, http.StatusSwitchingProtocols, got.resp.StatusCode,
		"апгрейд с «keep-alive, Upgrade» на путь WebSocket обязан проходить")
}

// Слушатель без маршрута sub апгрейдов не принимает вовсе: у оригинала на
// таком сервере нет обработчика события upgrade, и Node обслуживает запрос
// как обычный (server.js:56-99) — по префиксу маршрута.
func TestUpgradeOnListenerWithoutSubIsServedAsPlainRequest(t *testing.T) {
	h := newHarness(t, []string{config.RoutePub, config.RouteRest, config.RouteStat})

	got := exchange(t, h.handler, upgradeRequest(http.MethodGet, "/bitrix/pub/?CHANNEL_ID="+chanPrivate, "websocket", "Upgrade"))

	assert.Equalf(t, http.StatusOK, got.resp.StatusCode, "запрос с Upgrade обслуживает статистика каналов pub")
	assert.Equalf(t, "*", got.resp.Header.Get("Access-Control-Allow-Origin"), "это обычный ответ маршрута, а не отказ рукопожатия")
}

// Отказ рукопожатия виден эксплуатанту: счётчик отказов WebSocket на стадии
// upgrade и запись в журнале с причиной; повторы записи прореживаются.
func TestRefusedUpgradeIsLoggedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	for range 3 {
		got := exchange(t, h.handler, upgradeRequest(http.MethodGet, "/bitrix/subws/x", "websocket", "Upgrade"))
		require.Equalf(t, http.StatusBadRequest, got.resp.StatusCode, "апгрейд мимо пути отвергается")
	}

	rec, found := h.logs.find("апгрейд WebSocket отклонён")
	require.Truef(t, found, "отказ обязан оставлять запись в журнале, лог: %v", h.logs.all())
	assert.Equalf(t, "/bitrix/subws/x", rec["path"], "запись называет путь: %v", rec)
	assert.Equalf(t, 1, h.logs.count("апгрейд WebSocket отклонён"), "повторы прореживаются, лог: %v", h.logs.all())
	assert.Equalf(t, []string{wsOpUpgrade, wsOpUpgrade, wsOpUpgrade}, spy.websocketFailures(),
		"каждый отказ рукопожатия считается метрикой")
}
