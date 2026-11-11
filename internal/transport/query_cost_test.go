package transport

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Query запроса разбирается один раз — в обвязке маршрута, — и решения
// обвязки и обработчика читают разобранное (СК-22). Разбор строки из
// уникальных пар стоит памяти, кратной её длине, а строка запроса на прямом
// слушателе ограничена только max_header_bytes (по умолчанию 64 КиБ, до
// ADR-0061 — 1 МиБ, и эксплуатант вправе вернуть мегабайт): каждый лишний
// разбор на мегабайте — десятки мегабайт мусора на неаутентифицированный
// запрос, ещё до проверки подписи. Цена разбора здесь — выделения одного
// вызова searchParams на том же запросе; запрос маршрута обязан стоить меньше
// полутора таких: с порогом в два разбора лишний разбор ловился через раз —
// отношение с ним 1,99–2,07.

// largeQuery — query не короче size байт из уникальных пар, не задевающих ни
// одного параметра контракта: подписи в нём нет, и без подписанного канала
// запрос отвергается.
func largeQuery(size int) string {
	var b strings.Builder
	b.Grow(size + 16)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString("q")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("=v")
	}
	return b.String()
}

// parseCost — выделения одного разбора query запроса r.
func parseCost(r *http.Request) uint64 {
	return allocated(func() { _ = searchParams(r) })
}

// queryCostSize — длина query случаев: достаточно, чтобы разбор затмил
// постоянные расходы запроса, и немного, чтобы прогон под -race был быстрым.
const queryCostSize = 256 << 10

// Каждый HTTP-маршрут разбирает query одного отвергнутого запроса один раз:
// подписка без канала (4010), /rest/ без публичного канала (4012), текстовая
// публикация с неразобранным каналом (4010 после подтверждения приёма),
// присутствие каналов и статистика процессов, — и подписка с подписанным
// каналом и курсором, дожившая до таймаута опроса: разбор после проверки
// подписи виден только на ней.
func TestRouteParsesQueryOnce(t *testing.T) {
	query := largeQuery(queryCostSize)
	for _, tt := range []struct {
		name    string
		request func(t *testing.T) *http.Request
	}{
		{"GET /bitrix/sub/", func(t *testing.T) *http.Request { return get(t, "/bitrix/sub/?"+query) }},
		{"GET /bitrix/sub/ с подписью и курсором", func(t *testing.T) *http.Request {
			return get(t, subscribeTarget(t, chanPrivate, "mid=17858749350000000000000003", query))
		}},
		{"POST /bitrix/rest/", func(t *testing.T) *http.Request { return post(t, "/bitrix/rest/?"+query, "") }},
		{"POST /bitrix/pub/", func(t *testing.T) *http.Request { return post(t, "/bitrix/pub/?"+query, `{"n":1}`) }},
		{"GET /bitrix/pub/", func(t *testing.T) *http.Request { return get(t, "/bitrix/pub/?"+query) }},
		{"GET /server-stat/", func(t *testing.T) *http.Request { return get(t, "/server-stat/?"+query) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFullHarness(t)
			one := parseCost(tt.request(t))
			r := tt.request(t)

			spent := allocated(func() { require.NoError(t, h.do(r).Body.Close()) })

			assert.Lessf(t, spent, one*3/2,
				"запрос с query в %d КиБ выделил %d КиБ при %d КиБ на один разбор: query разбирается больше одного раза",
				queryCostSize>>10, spent>>10, one>>10)
		})
	}
}

// WebSocket разбирал query чаще всех — обвязка, режим, CHANNEL_ID и курсор
// после апгрейда, — а соединение с подписанным каналом проходит их все.
func TestWebSocketParsesQueryOnce(t *testing.T) {
	h := newWSHarness(t)
	target := wsTarget(t, chanPrivate, largeQuery(queryCostSize))
	one := parseCost(get(t, target))

	spent := allocated(func() {
		c, _, err := h.dial(t, target, nil)
		require.NoErrorf(t, err, "апгрейд с подписанным каналом и длинным query обязан проходить")
		h.awaitSubscribed(t, 1)
		require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
		require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 0 }, wsWait, time.Millisecond,
			"закрытое клиентом соединение обязано сняться с реестра")
	})

	assert.Lessf(t, spent, one*3/2,
		"соединение с query в %d КиБ выделило %d КиБ при %d КиБ на один разбор: query разбирается больше одного раза",
		queryCostSize>>10, spent>>10, one>>10)
}

// BenchmarkRouteLargeQuery — цена отвергнутого запроса без подписи с query в
// 1 МиБ из уникальных пар (СК-22): до правки query разбирался трижды — пять
// раз у WebSocket, — после неё один раз.
func BenchmarkRouteLargeQuery(b *testing.B) {
	query := largeQuery(1 << 20)
	for _, tt := range []struct{ name, method, target string }{
		{"sub", http.MethodGet, "/bitrix/sub/?" + query},
		{"rest", http.MethodPost, "/bitrix/rest/?" + query},
		{"pub", http.MethodPost, "/bitrix/pub/?" + query},
	} {
		b.Run(tt.name, func(b *testing.B) {
			h := newFullHarness(b)
			b.ReportAllocs()
			for b.Loop() {
				r, err := http.NewRequestWithContext(b.Context(), tt.method, tt.target, strings.NewReader(`{"n":1}`))
				if err != nil {
					b.Fatalf("запрос не собрался: %v", err)
				}
				r.RequestURI = tt.target
				r.RemoteAddr = "203.0.113.7:5555"
				_ = h.do(r).Body.Close()
			}
		})
	}
}
