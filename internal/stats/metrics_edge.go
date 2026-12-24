package stats

import "strconv"

const (
	TransportWebSocket = "websocket"
	TransportPolling   = "longpoll"
)

const (
	UnparsableMethod  = "method"
	UnparsableTarget  = "target"
	UnparsableConnect = "connect"
)

const (
	InputTextFrame       = "text_frame"
	InputNoPublicChannel = "no_public_channel"
	InputCursor          = "cursor"
	InputBodyTooLarge    = "body_too_large"
	InputBodyTimeout     = "body_timeout"
	InputPprofForbidden  = "pprof_forbidden"
)

const (
	LimitProcess = "process"
	LimitAddr    = "addr"
)

const (
	DriverStore    = "store"
	DriverBus      = "bus"
	DriverPresence = "presence"
	DriverTenants  = "tenants"
)

func (m *Metrics) ConnectionOpened(transport string) { m.connections.WithLabelValues(transport).Inc() }
func (m *Metrics) ConnectionClosed(transport string) { m.connections.WithLabelValues(transport).Dec() }

func (m *Metrics) BusDisconnected() { m.busBreaks.Inc() }

func (m *Metrics) DriverUp(driver string, up bool) {
	value := 0.0
	if up {
		value = 1
	}
	m.driverUp.WithLabelValues(driver).Set(value)
}

func (m *Metrics) DriverFailed(driver, op string) {
	m.driverErrors.WithLabelValues(driver, op).Inc()
}

func (m *Metrics) TenantRejected(code int) {
	m.tenantReject.WithLabelValues(strconv.Itoa(code)).Inc()
}

func (m *Metrics) ProtocolV5Rejected() { m.protocolV5.Inc() }

func (m *Metrics) TargetRejected() { m.targetReject.Inc() }

func (m *Metrics) TenantPrefixUnknown() { m.prefixUnknown.Inc() }

func (m *Metrics) RequestUnparsable(reason string) { m.unparsable.WithLabelValues(reason).Inc() }

func (m *Metrics) PublicationRefused(tenant string, code int) {
	m.pubRefused.WithLabelValues(tenant, strconv.Itoa(code)).Inc()
}

func (m *Metrics) PublishAuthRefused(tenant, reason string) {
	m.pubAuthRefused.WithLabelValues(tenant, reason).Inc()
}

func (m *Metrics) ClientInputRejected(reason string) { m.inputReject.WithLabelValues(reason).Inc() }

func (m *Metrics) ConnectionEvicted() { m.evicted.Inc() }

func (m *Metrics) PongSkipped() { m.pongSkipped.Inc() }

func (m *Metrics) ConnectionRefused(limit string) { m.connRefused.WithLabelValues(limit).Inc() }

func (m *Metrics) RateLimited(class string) { m.rateLimited.WithLabelValues(class).Inc() }

func (m *Metrics) WebSocketFailed(op string) { m.websocketErrs.WithLabelValues(op).Inc() }

const (
	ServerErrorTLSHandshake = "tls_handshake"
	ServerErrorPanic        = "panic"
	ServerErrorAccept       = "accept"
	ServerErrorOther        = "other"
)

func (m *Metrics) HTTPServerFailed(kind string) { m.serverErrors.WithLabelValues(kind).Inc() }
