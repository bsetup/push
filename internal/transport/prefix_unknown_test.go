package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Неизвестный префикс (ADR-0078, п. 4): ответ — обычный 404 или отказ
// рукопожатия, а опечатка в shared_server_address или path_to_* видна
// счётчиком и прореженной записью.

const msgUnknownPrefix = "префикс пути не называет ни одного арендатора"

// Сегмент, похожий на id, при остатке-маршруте даёт 404 и учитывается: счётчик
// видит каждый запрос, журнал получает одну запись на окно по постоянному ключу
// (logrepeat), сколько бы разных сегментов ни пришло. Остаток без маршрута,
// сегмент не по грамматике id и срезанный известный префикс опечаткой не
// считаются.
func TestUnknownPrefixIsCountedAndWarnedOnce(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, prefixTenants(t), withMetrics(spy))

	for _, r := range []*http.Request{
		get(t, "/portal-x/bitrix/pub/?CHANNEL_ID="+chanPrivate),
		get(t, "/portal-y"+subscribeTarget(t, chanPrivate)),
		optionsRequest(t, "/portal-z/bitrix/subws/"),
		// Не опечатка префикса: остатка-маршрута нет, сегмент не id, срезан
		// известный префикс.
		get(t, "/portal-x/foo"),
		post(t, "/portal-x/bitrix/sub/", ""),
		get(t, "/-x/bitrix/pub/"),
		get(t, "/portal-a/portal-x/bitrix/pub/"),
	} {
		assert.Equalf(t, http.StatusNotFound, status(t, h.do(r)), "%s %s маршрута не находит", r.Method, r.RequestURI)
	}

	assert.Equalf(t, 3, spy.unknownPrefixes(), "счётчик видит каждый неизвестный префикс при остатке-маршруте")
	rec, found := h.logs.find(msgUnknownPrefix)
	require.Truef(t, found, "неизвестный префикс обязан оставлять запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "запись — предупреждение: %v", rec)
	assert.Equalf(t, "portal-x", rec["prefix"], "запись называет сегмент: %v", rec)
	assert.Equalf(t, "/portal-x/bitrix/pub/", rec["path"], "запись называет путь запроса: %v", rec)
	assert.Equalf(t, 1, h.logs.count(msgUnknownPrefix),
		"записи прореживаются одним ключом: сегмент в ключ не входит, лог: %v", h.logs.all())
}

// Апгрейд на неизвестный префикс с остатком-путём WebSocket тоже учитывается:
// в облачном режиме браузер портала с опечаткой в адресе стучится сюда
// (ADR-0078, п. 4).
func TestUnknownPrefixOfUpgradeIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, prefixTenants(t), withMetrics(spy))
	query := "?CHANNEL_ID=" + channelID(t, chanPrivate)
	upgrade := func(target string) int {
		return exchange(t, h.handler, upgradeRequest(http.MethodGet, target, "websocket", "Upgrade")).resp.StatusCode
	}

	code := upgrade("/portal-x/bitrix/subws/" + query)
	require.Equalf(t, http.StatusBadRequest, code, "апгрейд на неизвестный префикс отвергается")
	assert.Equalf(t, 1, spy.unknownPrefixes(), "апгрейд с остатком — путём WebSocket — учтён")

	code = upgrade("/portal-x/bitrix/subws/x" + query)
	require.Equalf(t, http.StatusBadRequest, code, "апгрейд мимо пути отвергается")
	assert.Equalf(t, 1, spy.unknownPrefixes(), "апгрейд сравнивается точно: остаток с суффиксом не маршрут")
}
