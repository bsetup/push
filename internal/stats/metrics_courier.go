package stats

import "github.com/prometheus/client_golang/prometheus"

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

func (m *Metrics) BusRetried() { m.busRetries.Inc() }

func (m *Metrics) BusUnsent(reason string, envelopes int) {
	if envelopes <= 0 {
		return
	}
	m.busUnsent.WithLabelValues(reason).Add(float64(envelopes))
}
