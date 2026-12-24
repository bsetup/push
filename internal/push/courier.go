package push

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Отправитель не блокирует локальную доставку на зависшей шине и группирует конверты ради RTT (ADR-0053).

const (
	defaultBusQueueMessages = 10_000
	defaultBusQueueBytes    = 64 << 20

	busBatchMessages = partMessages
	busBatchBytes    = partBytes
)

type courier struct {
	tenant string

	mu    sync.Mutex
	queue []Envelope
	msgs  int
	bytes int
	busy  bool
	idle  chan struct{}

	seq uint64

	// gen отличает пачку до сброса, уже посчитанную остановкой.
	gen uint64
}

func (c *Core) courierOf(tenantID string) *courier {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	k := c.couriers[tenantID]
	if k == nil {
		k = &courier{tenant: tenantID}
		c.couriers[tenantID] = k
	}
	return k
}

func (c *Core) nextSeq(tenantID string) uint64 {
	k := c.courierOf(tenantID)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.seq++
	return k.seq
}

func (c *Core) ship(env Envelope) {
	size := len(env.Message.GetBody())
	k := c.courierOf(env.Tenant)
	k.mu.Lock()
	if k.msgs > 0 && (k.msgs+1 > c.busQueueMessages || k.bytes+size > c.busQueueBytes) {
		queued := k.msgs
		k.mu.Unlock()
		c.metrics.BusUnsent(BusUnsentOverflow, 1)
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-queue/"+env.Tenant,
			"конверт не отправлен на шину: очередь шины полна",
			slog.String("tenant", env.Tenant), slog.String("mid", midString(env.Message)),
			slog.Int("queued", queued))
		return
	}
	k.queue = append(k.queue, env)
	k.msgs++
	k.bytes += size
	c.metrics.BusQueue(env.Tenant, k.msgs)
	if !k.busy {
		k.busy = true
		k.idle = make(chan struct{})
		go c.carry(k)
	}
	k.mu.Unlock()
}

// Отправляемая и повторяемая пачка остаётся в счёте очереди.
func (c *Core) carry(k *courier) {
	for {
		k.mu.Lock()
		if len(k.queue) == 0 {
			k.queue = nil
			k.busy = false
			close(k.idle)
			k.mu.Unlock()
			return
		}
		batch, size := k.take()
		gen := k.gen
		k.mu.Unlock()

		outcome, cause := c.send(k.tenant, batch)

		k.mu.Lock()
		// Сброшенная остановкой пачка уже посчитана; поздний исход не принадлежит отправителю.
		own := k.gen == gen
		dropped := len(batch)
		switch {
		case !own:
		case outcome == sendAbandoned:
			dropped = k.dropQueue()
		default:
			k.msgs -= len(batch)
			k.bytes -= size
		}
		c.metrics.BusQueue(k.tenant, k.msgs)
		k.mu.Unlock()
		if own && outcome != sendOK {
			c.unsent(k.tenant, outcome, dropped, cause)
		}
		if !own {
			c.lateOutcome(k.tenant, outcome, len(batch), cause)
		}
	}
}

// take вызывается под k.mu.
func (k *courier) take() ([]Envelope, int) {
	n, size := 0, 0
	for ; n < len(k.queue) && n < busBatchMessages; n++ {
		body := len(k.queue[n].Message.GetBody())
		if n > 0 && size+body > busBatchBytes {
			break
		}
		size += body
	}
	batch := make([]Envelope, n)
	copy(batch, k.queue[:n])
	clear(k.queue[:n])
	k.queue = k.queue[n:]
	return batch, size
}

// dropQueue вызывается под k.mu.
func (k *courier) dropQueue() int {
	lost := k.msgs
	clear(k.queue)
	k.queue = k.queue[:0]
	k.msgs, k.bytes = 0, 0
	k.gen++
	return lost
}

func (c *Core) busyCourier() (string, <-chan struct{}) {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	for tenantID, k := range c.couriers {
		k.mu.Lock()
		busy, idle, queued := k.busy, k.idle, k.msgs
		k.mu.Unlock()
		if busy {
			return fmt.Sprintf("очередь шины арендатора %q (конвертов: %d; висит или лежит шина)", tenantID, queued), idle
		}
	}
	return "", nil
}
