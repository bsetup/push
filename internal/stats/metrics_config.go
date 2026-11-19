package stats

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Перечитывание по SIGHUP: конфигурации (FR-57, ADR-0070) и, независимо от
// неё, пар TLS слушателей (FR-63, ADR-0077). Итог каждого перечитывания —
// запись в журнале, а счётчик нужен тревоге: systemctl reload может вернуться
// до того, как процесс применит набор (ADR-0071), и отказ, случившийся уже в
// процессе, оператор иначе увидит только в журнале.

// Значения метки result у bsetup_push_config_reloads_total и
// bsetup_push_tls_reloads_total: перечитывание применено (арендаторы свежего
// набора действуют, пара по действующему пути прочитана) или отвергнуто, и
// остаются действующими набор и пара, бывшие до него.
const (
	ReloadApplied = "applied"
	ReloadRefused = "refused"
)

func newConfigReloads() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bsetup_push_config_reloads_total",
		Help: "Перечитывания конфигурации по SIGHUP по итогу: применено или отвергнуто — действуют прежние арендаторы " +
			"(ADR-0070); пары TLS слушателей считает bsetup_push_tls_reloads_total (ADR-0077).",
	}, []string{"result"})
}

func newTLSReloads() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bsetup_push_tls_reloads_total",
		Help: "Перечитывания пар TLS слушателей по SIGHUP, по паре и итогу: прочитана по действующему пути или " +
			"отвергнута — действует прежняя; арендаторы того же SIGHUP считает bsetup_push_config_reloads_total (ADR-0077).",
	}, []string{"result"})
}

func newTLSNotAfter() *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "bsetup_push_tls_cert_not_after_seconds",
		Help: "Срок действия сертификата слушателя (notAfter, Unix-время) по адресу listener[].address: " +
			"после старта и после каждого перечитывания пары (ADR-0077).",
	}, []string{"listener"})
}

// ConfigReloaded считает перечитывание конфигурации по итогу: ReloadApplied
// или ReloadRefused.
func (m *Metrics) ConfigReloaded(result string) { m.configReloads.WithLabelValues(result).Inc() }

// TLSReloaded считает перечитывание пары TLS одного слушателя по итогу:
// ReloadApplied или ReloadRefused.
func (m *Metrics) TLSReloaded(result string) { m.tlsReloads.WithLabelValues(result).Inc() }

// TLSCertNotAfter ставит срок действия сертификата слушателя listener.
func (m *Metrics) TLSCertNotAfter(listener string, notAfter time.Time) {
	m.tlsNotAfter.WithLabelValues(listener).Set(float64(notAfter.Unix()))
}
