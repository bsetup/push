package hub

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

type Reason int32

const (
	ReasonActive Reason = iota
	ReasonRemoved
	ReasonOverflow
	ReasonEvicted
	// При Resync очередь нельзя отдавать: курсор перескочит потерянные конверты (ADR-0080).
	ReasonResync
)

func (r Reason) String() string {
	switch r {
	case ReasonActive:
		return "активно"
	case ReasonRemoved:
		return "снято с учёта"
	case ReasonOverflow:
		return "буфер писателя переполнен"
	case ReasonEvicted:
		return "вытеснено лимитом соединений на канал"
	case ReasonResync:
		return "конверты шины потеряны: снято ради докачки"
	default:
		return "неизвестно"
	}
}

func (r Reason) Code() protocol.Code {
	if r == ReasonEvicted {
		return protocol.CodeTooManyConnections
	}
	return 0
}

// Срез растёт с очередью; канал на целую партию занимал бы память заранее (ADR-0043).
type Conn struct {
	tenant string
	refs   []channel.Ref

	mu    sync.Mutex
	queue []*protocol.Outgoing
	head  int
	ready chan struct{}

	ctx    context.Context //nolint:containedctx // жизнь записи писателя, а не запроса (ADR-0043)
	cancel context.CancelFunc

	// buffered включает очередь, окно коалесцирования и текущую запись.
	buffered atomic.Int64

	// binds собирается до регистрации и больше не меняется.
	binds []binding

	once   sync.Once
	reason atomic.Int32
}

// Ready может сигнализировать при пустой очереди; Take тогда вернёт nil.
func (c *Conn) Ready() <-chan struct{} { return c.ready }

// После Take потребитель обязан вызвать Release, когда сообщение отдано или отброшено.
func (c *Conn) Take() *protocol.Outgoing {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.head == len(c.queue) {
		return nil
	}
	o := c.queue[c.head]
	c.queue[c.head] = nil
	c.head++
	switch {
	case c.head == len(c.queue):
		c.queue = c.queue[:0]
		c.head = 0
		return o
	case c.head >= len(c.queue)-c.head:
		c.compact()
	}
	c.signal()
	return o
}

// compact не даёт непрочитанному хвосту бесконечно растить массив; вызывается под c.mu.
func (c *Conn) compact() {
	rest := c.queue[c.head:]
	if cap(c.queue) > retainedQueue && 4*len(rest) < cap(c.queue) {
		c.queue = append(make([]*protocol.Outgoing, 0, max(2*len(rest), retainedQueue)), rest...)
		c.head = 0
		return
	}
	n := copy(c.queue, rest)
	clear(c.queue[n:])
	c.queue = c.queue[:n]
	c.head = 0
}

func (c *Conn) Queued() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue) - c.head
}

const retainedQueue = 64

func (c *Conn) push(o *protocol.Outgoing) {
	c.mu.Lock()
	c.queue = append(c.queue, o)
	c.mu.Unlock()
	c.signal()
}

func (c *Conn) signal() {
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

func (c *Conn) Release(o *protocol.Outgoing) { c.buffered.Add(-o.Size()) }

func (c *Conn) Done() <-chan struct{} { return c.ctx.Done() }

func (c *Conn) Context() context.Context { return c.ctx }

func (c *Conn) Reason() Reason { return Reason(c.reason.Load()) }

func (c *Conn) Tenant() string { return c.tenant }

func (c *Conn) Refs() []channel.Ref { return slices.Clone(c.refs) }

// Пустой буфер принимает большое сообщение, иначе оно не доставится никогда.
func (c *Conn) reserve(size, limit int64) bool {
	for {
		held := c.buffered.Load()
		if held > 0 && held+size > limit {
			return false
		}
		if c.buffered.CompareAndSwap(held, held+size) {
			return true
		}
	}
}

func (c *Conn) closed() bool { return c.ctx.Err() != nil }

func (c *Conn) close(r Reason) bool {
	closed := false
	c.once.Do(func() {
		c.reason.Store(int32(r))
		c.cancel()
		closed = true
	})
	return closed
}
