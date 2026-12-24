package transport

type Counters interface {
	WebSocketOpened()
	WebSocketClosed()
	PollingOpened()
	PollingClosed()
}

type nopCounters struct{}

func (nopCounters) WebSocketOpened() {}
func (nopCounters) WebSocketClosed() {}
func (nopCounters) PollingOpened()   {}
func (nopCounters) PollingClosed()   {}
