package transport

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/logrepeat"
)

// Отказ по телу запроса — 413 и 408 — виден счётчиком на каждый и одной
// записью warn на окно (СК-222). Отказ по объявленной длине клиенту ничего не
// стоит: заголовок Content-Length сверх max_payload и закрытое соединение, — и
// без прореживания маршрут, открытый наружу, писал строку журнала на запрос.

// stalledBody — тело, чтение которого кончается сроком, как у клиента, не
// дославшего тело за read_body_timeout.
type stalledBody struct{}

func (stalledBody) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

// Поток отказов 413 — по объявленной длине и при чтении тела без неё — одна
// запись на окно, метрика — каждый.
func TestOversizedBodyRefusalsAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy), func(o *tuning) { o.Limits.MaxPayload = 64 })
	clk := withClock(h)
	refuse := func(i int) {
		r := post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))
		if i%2 == 1 {
			r = chunked(r)
		}
		resp := h.do(r)
		require.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "тело сверх предела — 413")
		require.NoError(t, resp.Body.Close())
	}

	const refusals = 20
	for i := range refusals {
		refuse(i)
	}

	assert.Equalf(t, refusals, spy.inputRejections(InputBodyTooLarge), "метрика обязана считать каждый отказ")
	rec, ok := h.logs.find(msgBodyTooLarge)
	require.Truef(t, ok, "отказ обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "pub", rec["route"], "запись называет маршрут")
	assert.Equalf(t, "203.0.113.7", rec["client"], "запись называет адрес клиента")
	assertThinned(t, h, msgBodyTooLarge, refusals, func() {
		clk.advance(logrepeat.DefaultWindow)
		refuse(1)
	})
}

// Поток отказов 408 — так же.
func TestStalledBodyRefusalsAreThinnedButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))
	clk := withClock(h)
	refuse := func() {
		r := post(t, publishTarget(chanPrivate), "")
		r.Body = io.NopCloser(stalledBody{})
		r.ContentLength = -1
		resp := h.do(r)
		require.Equalf(t, http.StatusRequestTimeout, resp.StatusCode, "тело не дочитано в срок — 408")
		require.NoError(t, resp.Body.Close())
	}

	const refusals = 20
	for range refusals {
		refuse()
	}

	assert.Equalf(t, refusals, spy.inputRejections(InputBodyTimeout), "метрика обязана считать каждый отказ")
	assertThinned(t, h, msgBodyTimeout, refusals, func() {
		clk.advance(logrepeat.DefaultWindow)
		refuse()
	})
}
