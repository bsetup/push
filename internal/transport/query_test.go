package transport

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Параметры запроса читаются так же, как у оригинала:
// new URLSearchParams(request.url.split('?')[1]) (connection.js:24-25) —
// query между первым и вторым «?», пары через «&», «+» — пробел, битая
// последовательность «%» остаётся как есть, «;» разделителем не является, а
// невалидный после раскодирования UTF-8 заменяется на U+FFFD. Ожидания сняты с
// URLSearchParams Node 22; url.ParseQuery расходится с ним в каждой строке,
// помеченной «Go:».
func TestSearchParamsFollowURLSearchParams(t *testing.T) {
	for _, tt := range []struct {
		name, target, key string
		want              string
		present           bool
	}{
		{"второй «?» обрывает query (Go: всё после первого)", "/s/?a=1?b=2&c=3", "a", "1", true},
		{"после второго «?» параметров нет", "/s/?a=1?b=2&c=3", "c", "", false},
		{"«;» — часть значения (Go: пара выброшена)", "/s/?mid=1;&mid=2", "mid", "1;", true},
		{"битый «%» остаётся как есть (Go: пара выброшена)", "/s/?mid=1%zz&mid=2", "mid", "1%zz", true},
		{"«%» в конце строки", "/s/?a=1%", "a", "1%", true},
		{"вторая цифра «%» не hex", "/s/?a=%4z", "a", "%4z", true},
		{"первая цифра «%» не hex", "/s/?a=%z4", "a", "%z4", true},
		{"«%» с одной цифрой перед «&»", "/s/?a=%A&b=1", "a", "%A", true},
		{"«%» перед кодом", "/s/?a=%%41", "a", "%A", true},
		{"«+» — пробел", "/s/?a=1+2", "a", "1 2", true},
		{"%2B — плюс", "/s/?a=%2B", "a", "+", true},
		{"раскодированный UTF-8", "/s/?a=%C3%A9", "a", "é", true},
		{"оборванный UTF-8 — U+FFFD", "/s/?a=%C3", "a", "�", true},
		{"каждая неполная последовательность — свой U+FFFD", "/s/?a=%C0%AF", "a", "��", true},
		{"два одиноких продолжения — два U+FFFD", "/s/?a=%80%80", "a", "\uFFFD\uFFFD", true},
		{"оборванная тройка и буква", "/s/?a=%E2%82A", "a", "\uFFFDA", true},
		{"имя без «=» — пустое значение", "/s/?flag&a=1", "flag", "", true},
		{"раскодируется и имя", "/s/?%61=1", "a", "1", true},
		{"пустые пары пропускаются", "/s/?&&a=1&", "a", "1", true},
		{"первое из повторов", "/s/?a=1&a=2", "a", "1", true},
		{"без query параметров нет", "/s/", "a", "", false},
		{"фрагмент — часть значения, как в request.url", "/s/?a=1#x", "a", "1#x", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := searchParams(httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil))

			assert.Equalf(t, tt.present, got.Has(tt.key), "наличие %q в %q", tt.key, tt.target)
			assert.Equalf(t, tt.want, got.Get(tt.key), "значение %q в %q", tt.key, tt.target)
		})
	}
}

// Второй «?» в URL подписки: оригинал читает CHANNEL_ID до него и подписывает
// клиента, а net/http склеил бы хвост с каналом, и подпись не сошлась бы
// (4010). Расхождение найдено дифференциальным фаззингом (аудит П11-13).
func TestSubscriptionReadsQueryUpToSecondQuestionMark(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/sub/?CHANNEL_ID="+channelID(t, chanPrivate)+"?revision=19"))

	assert.Equalf(t, http.StatusNotModified, status(t, resp),
		"CHANNEL_ID читается до второго «?», и подписка обслуживается до таймаута")
}

// Битая последовательность «%» в первом mid: оригинал берёт первое значение
// как есть, и оно не проходит регулярку курсора — запрос обслуживается без
// курсора. net/http выбросил бы такую пару, и курсором стал бы второй mid
// (аудит П11-13).
func TestFirstCursorWithBrokenPercentMeansNoCursor(t *testing.T) {
	h := newFullHarness(t)
	first := h.publish(t, chanPrivate, `{"n":1}`, 60)
	last := h.publish(t, chanPrivate, `{"n":2}`, 60)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+first.String()+"%zz", "mid="+first.String())))
	defer func() { require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается") }()

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode,
		"первый mid с битым «%%» — отсутствие курсора: докачки нет, подписка ждёт до таймаута")
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
		"без курсора по таймауту отдаётся реальный последний идентификатор канала")
}
