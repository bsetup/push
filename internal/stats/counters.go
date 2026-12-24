package stats

import "sync/atomic"

type Counters struct {
	websockets atomic.Int64
	pollings   atomic.Int64
}

func NewCounters() *Counters { return &Counters{} }

// Транспорт знает тип соединения; hub этого признака не хранит.
func (c *Counters) WebSocketOpened() { c.websockets.Add(1) }
func (c *Counters) WebSocketClosed() { c.websockets.Add(-1) }
func (c *Counters) PollingOpened()   { c.pollings.Add(1) }
func (c *Counters) PollingClosed()   { c.pollings.Add(-1) }

func (c *Counters) Connections() (websockets, pollings int) {
	return int(c.websockets.Load()), int(c.pollings.Load())
}
