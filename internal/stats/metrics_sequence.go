package stats

import "github.com/prometheus/client_golang/prometheus"

func newBusDuplicates() prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{
		Name: "bsetup_push_bus_duplicates_total",
		Help: "Конверты шины, отброшенные повтором: номер не больше последнего у пары (издатель, арендатор) (ADR-0080).",
	})
}

func newBusSequenceGaps() prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{
		Name: "bsetup_push_bus_sequence_gaps_total",
		Help: "Разрывы номеров конвертов шины: издатель потерял конверты арендатора, соединения арендатора на этом " +
			"инстансе закрыты, клиенты докачают пропущенное (ADR-0080).",
	})
}

func (m *Metrics) BusDuplicate() { m.busDups.Inc() }

func (m *Metrics) BusSequenceGap() { m.busGaps.Inc() }
