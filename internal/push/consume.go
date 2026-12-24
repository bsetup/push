package push

import (
	"context"
	"fmt"
)

func (c *Core) Consume(ctx context.Context) error {
	stream, err := c.bus.Subscribe(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverBus, busOpSubscribe)
		return fmt.Errorf("подписка на шину: %w", err)
	}

	// Учёт номеров принадлежит только горутине Consume.
	seqs := newSequences(c.now)
	for {
		select {
		case <-ctx.Done():
			return nil
		case env, ok := <-stream:
			if !ok {
				return nil
			}
			if env.Broken {
				c.peers.freeze()
				continue
			}
			if env.Resync {
				// После Resync старые номера сбрасываются, чтобы разрыв не снял соединения повторно.
				seqs.reset()
				c.resync(ctx)
				continue
			}
			if env.Resumed {
				c.replay(ctx, seqs, env.Missed)
				continue
			}
			if env.Origin == c.origin {
				continue
			}
			if relay, _ := c.admit(ctx, seqs, env); relay {
				c.relay(env)
			}
		}
	}
}

func (c *Core) relay(env Envelope) {
	c.metrics.Delivered(env.Tenant, c.hub.Broadcast(env.Tenant, env.Rcpt, env.Message))
}
