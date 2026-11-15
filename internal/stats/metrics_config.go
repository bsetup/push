package stats

import "github.com/prometheus/client_golang/prometheus"

// Перечитывание конфигурации по SIGHUP (FR-57, ADR-0070). Итог каждого
// перечитывания — запись в журнале, а счётчик нужен тревоге: systemctl reload
// возвращается раньше, чем процесс применит набор, и отказ, случившийся уже в
// процессе, оператор иначе увидит только в журнале.

// Значения метки result у bsetup_push_config_reloads_total: перечитывание
// применено — арендаторы из свежего набора действуют, — или отвергнуто, и
// действуют прежние.
const (
	ReloadApplied = "applied"
	ReloadRefused = "refused"
)

func newConfigReloads() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bsetup_push_config_reloads_total",
		Help: "Перечитывания конфигурации по SIGHUP по итогу: применено или отвергнуто — действуют прежние арендаторы (ADR-0070).",
	}, []string{"result"})
}

// ConfigReloaded считает перечитывание конфигурации по итогу: ReloadApplied
// или ReloadRefused.
func (m *Metrics) ConfigReloaded(result string) { m.configReloads.WithLabelValues(result).Inc() }
