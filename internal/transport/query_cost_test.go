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

func parseCost(r *http.Request) uint64 {
	return allocated(func() { _ = searchParams(r) })
}

// Размер затмевает постоянные расходы и остаётся быстрым под -race.
const queryCostSize = 256 << 10

// Подписанный опрос обнаруживает повторный разбор после проверки подписи.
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
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFullHarness(t)
			one := parseCost(tt.request(t))
			r := tt.request(t)

			spent := allocated(func() { require.NoError(t, h.do(r).Body.Close()) })

			// Два разбора дали бы отношение выделений около двух; порог — полтора.
			assert.Lessf(t, spent, one*3/2,
				"запрос с query в %d КиБ выделил %d КиБ при %d КиБ на один разбор: query разбирается больше одного раза",
				queryCostSize>>10, spent>>10, one>>10)
		})
	}
}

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
				r.RemoteAddr = testPeerAddr
				_ = h.do(r).Body.Close()
			}
		})
	}
}
