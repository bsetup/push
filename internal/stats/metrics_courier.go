package stats

import "github.com/prometheus/client_golang/prometheus"

// Отправитель в шину (ADR-0053, ADR-0080): отказавшая пачка повторяется, пока
// шина её не примет, а конверт, которого шина так и не получила, считается по
// причине. Отказ пачки — один на пачку — считает driver_errors_total.

// Значения метки reason у bsetup_push_bus_unsent_total — почему конверт не
// ушёл на шину: очередь отправителя полна, публикация пачки упала с
// паникой, драйвер отверг пачку как неотправляемую, остановка не дождалась
// шины.
const (
	BusUnsentOverflow = "overflow"
	BusUnsentPanic    = "panic"
	BusUnsentRefused  = "refused"
	BusUnsentShutdown = "shutdown"
)

func newBusRetries() prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{
		Name: "bsetup_push_bus_publish_retries_total",
		Help: "Повторы отказавших пачек отправителем в шину: попытки сверх первой (ADR-0080).",
	})
}

func newBusUnsent() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bsetup_push_bus_unsent_total",
		Help: "Конверты, не отправленные на шину, по причине: остальные инстансы их не получат и увидят " +
			"разрыв номеров (ADR-0080).",
	}, []string{"reason"})
}

// BusRetried считает повтор отказавшей пачки — одну попытку сверх первой.
func (m *Metrics) BusRetried() { m.busRetries.Inc() }

// BusUnsent считает конверты, не отправленные на шину, по причине.
func (m *Metrics) BusUnsent(reason string, envelopes int) {
	if envelopes <= 0 {
		return
	}
	m.busUnsent.WithLabelValues(reason).Add(float64(envelopes))
}
