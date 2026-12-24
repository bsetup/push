package stats

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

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

func (m *Metrics) ConfigReloaded(result string) { m.configReloads.WithLabelValues(result).Inc() }

func (m *Metrics) TLSReloaded(result string) { m.tlsReloads.WithLabelValues(result).Inc() }

func (m *Metrics) TLSCertNotAfter(listener string, notAfter time.Time) {
	m.tlsNotAfter.WithLabelValues(listener).Set(float64(notAfter.Unix()))
}
