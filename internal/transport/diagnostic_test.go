package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func diagHarness(t *testing.T, diagKey string) *harness {
	t.Helper()
	return newFullHarness(t, func(o *tuning) {
		o.Limits.MaxPayload = 64
		o.Tenants = testTenantsWithTestKey(t, o.Limits, diagKey)
	})
}

func chunked(r *http.Request) *http.Request {
	r.ContentLength = -1
	r.TransferEncoding = []string{"chunked"}
	return r
}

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

func TestChunkedPayloadRejectionOfOrdinaryRequestIsLogged(t *testing.T) {
	h := diagHarness(t, "диагностический ключ стенда")

	resp := h.do(chunked(post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))))

	require.Equalf(t, http.StatusRequestEntityTooLarge, status(t, resp), "тело сверх предела — 413")
	assert.Equalf(t, 1, h.logs.count("тело запроса больше предела"),
		"боевой отказ по размеру обязан оставаться в логе, лог: %v", h.logs.all())
}

func TestDiagnosticMarkSuppressesOnlyPayloadRefusal(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	h := diagHarness(t, diagKey)

	resp := h.do(get(t, subscribeTargetRaw(diagnosticChannel(t, diagKey, chanPrivate), "mid=not-a-cursor")))

	require.Equalf(t, http.StatusNotModified, status(t, resp), "диагностическая подписка обслуживается как обычная")
	assert.Equalf(t, 1, h.logs.count("курсор докачки не разобран, запрос обслуживается как подписка без курсора"),
		"запись о негодном курсоре диагностического запроса не подавляется, лог: %v", h.logs.all())
}
