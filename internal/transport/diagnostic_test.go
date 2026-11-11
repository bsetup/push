package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diagHarness — слушатель с диагностическим ключом и пределом тела в 64 байта.
func diagHarness(t *testing.T, diagKey string) *harness {
	t.Helper()
	return newFullHarness(t, func(o *tuning) {
		o.Limits.MaxPayload = 64
		o.Tenants = testTenantsWithTestKey(t, o.Limits, diagKey)
	})
}

// chunked — тело без объявленной длины: до чтения его размер неизвестен, и
// предел держит только чтение.
func chunked(r *http.Request) *http.Request {
	r.ContentLength = -1
	r.TransferEncoding = []string{"chunked"}
	return r
}

// FR-53 действует на любой отказ по размеру тела, а не только на объявленную
// длину: у оригинала журнал глушит одна проверка testKey в processBody, через
// который идёт всякое тело (routing.js:302-318). Тело без объявленной длины
// отсекается при чтении, и диагностический запрос не оставляет записи и тут.
func TestChunkedPayloadRejectionOfDiagnosticRequestIsNotLogged(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	h := diagHarness(t, diagKey)

	resp := h.do(
		chunked(post(t, "/bitrix/pub/?CHANNEL_ID="+diagnosticChannel(t, diagKey, chanPrivate), strings.Repeat("x", 65))),
	)

	assert.Equalf(t, http.StatusRequestEntityTooLarge, status(t, resp),
		"диагностическая пометка отменяет запись в лог, а не сам отказ (FR-20)")
	assert.Zerof(t, h.logs.count("тело запроса больше предела"),
		"для диагностического запроса запись в лог обязана подавляться и без объявленной длины, лог: %v", h.logs.all())
}

// Отрицательный случай FR-53: запрос без диагностической подписи, с тем же
// телом без объявленной длины и при заданном test_key, журналируется — пометку
// даёт предъявленный ключ, а не его наличие в конфигурации.
func TestChunkedPayloadRejectionOfOrdinaryRequestIsLogged(t *testing.T) {
	h := diagHarness(t, "диагностический ключ стенда")

	resp := h.do(chunked(post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))))

	require.Equalf(t, http.StatusRequestEntityTooLarge, status(t, resp), "тело сверх предела — 413")
	assert.Equalf(t, 1, h.logs.count("тело запроса больше предела"),
		"боевой отказ по размеру обязан оставаться в логе, лог: %v", h.logs.all())
}

// Отрицательный случай FR-53: пометка глушит только отказ по размеру тела.
// Прочие записи о запросе диагностического соединения — здесь курсор, не
// прошедший грамматику, — пишутся как у любого другого (routing.js:313-316
// проверяет testKey лишь в этой ветке).
func TestDiagnosticMarkSuppressesOnlyPayloadRefusal(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	h := diagHarness(t, diagKey)

	resp := h.do(get(t, subscribeTargetRaw(diagnosticChannel(t, diagKey, chanPrivate), "mid=not-a-cursor")))

	require.Equalf(t, http.StatusNotModified, status(t, resp), "диагностическая подписка обслуживается как обычная")
	assert.Equalf(t, 1, h.logs.count("курсор докачки не разобран, запрос обслуживается как подписка без курсора"),
		"запись о негодном курсоре диагностического запроса не подавляется, лог: %v", h.logs.all())
}
