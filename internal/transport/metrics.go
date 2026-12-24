package transport

const (
	TransportWebSocket = "websocket"
	TransportPolling   = "longpoll"
)

const (
	wsOpUpgrade = "upgrade"
	wsOpWrite   = "write"
	wsOpClose   = "close"
	wsOpEncode  = "encode"
	wsOpTooBig  = "too_big"
)

const (
	InputTextFrame = "text_frame"

	InputNoPublicChannel = "no_public_channel"

	InputCursor = "cursor"

	InputBodyTooLarge = "body_too_large"

	InputBodyTimeout = "body_timeout"
)

type Metrics interface {
	ConnectionOpened(transport string)
	ConnectionClosed(transport string)

	TenantRejected(code int)

	ProtocolV5Rejected()

	TargetRejected()

	TenantPrefixUnknown()

	RequestUnparsable(reason string)

	WebSocketFailed(op string)

	PublicationRefused(tenant string, code int)

	PublishAuthRefused(tenant, reason string)

	ClientInputRejected(reason string)

	PongSkipped()

	ConnectionRefused(limit string)

	RateLimited(class string)
}

type nopMetrics struct{}

func (nopMetrics) ConnectionOpened(string)           {}
func (nopMetrics) ConnectionClosed(string)           {}
func (nopMetrics) TenantRejected(int)                {}
func (nopMetrics) ProtocolV5Rejected()               {}
func (nopMetrics) TargetRejected()                   {}
func (nopMetrics) TenantPrefixUnknown()              {}
func (nopMetrics) RequestUnparsable(string)          {}
func (nopMetrics) WebSocketFailed(string)            {}
func (nopMetrics) PublicationRefused(string, int)    {}
func (nopMetrics) PublishAuthRefused(string, string) {}
func (nopMetrics) ClientInputRejected(string)        {}
func (nopMetrics) PongSkipped()                      {}
func (nopMetrics) ConnectionRefused(string)          {}
func (nopMetrics) RateLimited(string)                {}
