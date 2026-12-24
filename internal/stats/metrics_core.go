package stats

import "time"

const (
	StoreOpCommit = "commit"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

const (
	PublishOK       = "ok"
	PublishError    = "error"
	PublishOverflow = "overflow"
	PublishUnknown  = "unknown"
)

const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
	CatchUpResync   = "resync"
)

func (m *Metrics) Published(tenant, result string) {
	m.published.WithLabelValues(tenant, result).Inc()
}

func (m *Metrics) UntrustedOverflow(tenant string) {
	m.untrustedOverflow.WithLabelValues(tenant).Inc()
}

func (m *Metrics) PublishQueue(tenant string, messages int) {
	m.publishQueue.WithLabelValues(tenant).Set(float64(messages))
}

func (m *Metrics) BusQueue(tenant string, envelopes int) {
	m.busQueue.WithLabelValues(tenant).Set(float64(envelopes))
}

func (m *Metrics) CatchUpTruncated(reason string) {
	m.catchUpTrim.WithLabelValues(reason).Inc()
}

func (m *Metrics) Delivered(tenant string, n int) {
	if n <= 0 {
		return
	}
	m.delivered.WithLabelValues(tenant).Add(float64(n))
}

func (m *Metrics) StoreOp(op string, d time.Duration) {
	m.storeOp.WithLabelValues(op).Observe(d.Seconds())
}

func (m *Metrics) WriterOverflow() { m.overflow.Inc() }
