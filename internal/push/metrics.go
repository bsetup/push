package push

import "time"

const (
	StoreOpCommit = "commit"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

const (
	PublishOK = "ok"

	PublishError = "error"

	PublishOverflow = "overflow"

	PublishUnknown = "unknown"
)

const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
	CatchUpResync   = "resync"
)

const (
	BusUnsentOverflow = "overflow"
	BusUnsentPanic    = "panic"
	BusUnsentRefused  = "refused"
	BusUnsentShutdown = "shutdown"
)

const (
	DriverStore    = "store"
	DriverBus      = "bus"
	DriverPresence = "presence"
)

const (
	busOpPublish        = "publish"
	busOpSubscribe      = "subscribe"
	presenceOpTouch     = "touch"
	presenceOpOnline    = "online"
	presenceOpProcesses = "processes"
)

type Metrics interface {
	Published(tenant, result string)

	UntrustedOverflow(tenant string)

	Delivered(tenant string, n int)

	CatchUpTruncated(reason string)

	PublishQueue(tenant string, messages int)

	BusQueue(tenant string, envelopes int)

	BusRetried()

	BusUnsent(reason string, envelopes int)

	BusDuplicate()

	BusSequenceGap()

	StoreOp(op string, d time.Duration)

	DriverFailed(driver, op string)
}

type nopMetrics struct{}

func (nopMetrics) Published(string, string)      {}
func (nopMetrics) UntrustedOverflow(string)      {}
func (nopMetrics) Delivered(string, int)         {}
func (nopMetrics) PublishQueue(string, int)      {}
func (nopMetrics) BusQueue(string, int)          {}
func (nopMetrics) BusRetried()                   {}
func (nopMetrics) BusUnsent(string, int)         {}
func (nopMetrics) BusDuplicate()                 {}
func (nopMetrics) BusSequenceGap()               {}
func (nopMetrics) CatchUpTruncated(string)       {}
func (nopMetrics) StoreOp(string, time.Duration) {}
func (nopMetrics) DriverFailed(string, string)   {}

func (c *Core) observeStore(op string, start time.Time, err error) {
	c.metrics.StoreOp(op, time.Since(start))
	if err != nil {
		c.metrics.DriverFailed(DriverStore, op)
	}
}
