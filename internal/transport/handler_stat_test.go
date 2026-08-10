package transport

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statBody — тело, которое отдаёт источник статистики в тестах транспорта.
// Сама сборка записи живёт в internal/stats и проверяется там; транспорту важно
// только то, что тело приходит от ядра и уходит клиенту как есть.
const statBody = `[{"pid":84213,"processUniqueId":"host-1-84213-9f2c7a1b","version":"1.2.3"}]`

// withServerStats подключает источник статистики к ядру случая.
func withServerStats(body string) func(*tuning) {
	return func(o *tuning) {
		o.ServerStats = func(context.Context) (string, error) { return body, nil }
	}
}

// GET /server-stat/ отдаёт массив записей живых процессов с Content-Type
// text/plain — несмотря на JSON внутри (FR-40, docs/compatibility.md §9.2,
// подтверждено стендом §11.1).
func TestServerStatAnswersJSONAsPlainText(t *testing.T) {
	h := newFullHarness(t, withServerStats(statBody))

	resp := h.do(get(t, "/server-stat/"))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "статистика процессов обязана отдаваться успехом")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"Content-Type у /server-stat/ — text/plain, несмотря на JSON в теле (§9.2)")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит на каждом ответе")
	assert.Equalf(t, statBody, body(t, resp), "тело обязано быть тем же JSON, что собрало ядро")
}

// Форму ответа выбирает режим соединения, а не маршрут: с binaryMode=true тот
// же JSON уходит внутри Response.serverStats.json (httprequest.js:35-50, §7.2).
func TestServerStatInBinaryModeAnswersFrame(t *testing.T) {
	h := newFullHarness(t, withServerStats(statBody))

	resp := h.do(get(t, "/server-stat/?binaryMode=true"))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "статистика процессов обязана отдаваться успехом")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"в binaryMode тело — кадр protobuf (FR-21)")

	batch := batchOf(t, resp)
	require.Lenf(t, batch.GetResponses(), 1, "статистика уходит одним Response в батче")
	assert.Equalf(t, statBody, batch.GetResponses()[0].GetServerStats().GetJson(),
		"кадр обязан нести тот же JSON, что и текстовый ответ (§9.2)")
}

// Маршрут /server-stat/ арендатора не требует: запись описывает процесс, а не
// портал (§9.2), и требовать на нём clientId в мультиарендной установке
// означало бы 4025 на диагностический запрос.
func TestStatRouteDoesNotRequireTenant(t *testing.T) {
	h := newFullHarness(t, twoTenants(t), withServerStats(statBody))

	resp := h.do(get(t, "/server-stat/"))

	assert.Equalf(t, http.StatusOK, resp.StatusCode,
		"stat обязан обслуживаться без clientId, а не отвечать 4025")
	assert.Equalf(t, statBody, body(t, resp), "ответ обязан быть статистикой процессов")
}

// Реестр присутствия недоступен — отвечать нечем: пустой массив скрыл бы от
// эксплуатанта ровно тот отказ, ради которого он и смотрит /server-stat/
// (NFR-13). Отказ уезжает в общую точку отображения и даёт 500.
func TestServerStatFailureAnswers500AndLogs(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.ServerStats = func(context.Context) (string, error) { return "", errors.New("реестр недоступен") }
	})

	resp := h.do(get(t, "/server-stat/"))

	assert.Equalf(t, http.StatusInternalServerError, resp.StatusCode,
		"недоступный источник статистики — отказ сервера, а не пустой ответ")
	assert.Emptyf(t, body(t, resp), "тело отказа без прикладного кода пустое (FR-25)")
	_, found := h.logs.find("запрос не обслужен")
	assert.Truef(t, found, "отказ обязан оставлять запись в журнале (NFR-13)")
}

// Источник статистики не подключён вовсе — тот же отказ, что и у недоступного
// реестра: молчаливого успеха у диагностического маршрута быть не должно.
func TestServerStatWithoutSourceAnswers500(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/server-stat/"))

	assert.Equalf(t, http.StatusInternalServerError, resp.StatusCode,
		"без источника статистики маршрут обязан отказывать, а не отвечать пустым массивом")
	require.NoError(t, resp.Body.Close())
}
