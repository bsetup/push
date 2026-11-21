package push

import (
	"context"
	"fmt"
)

// Приём с межинстансной шины: рассылка чужих конвертов локальным соединениям,
// сверка их номеров (sequence.go) и реакция на разрыв подписки (ADR-0044,
// ADR-0080).

// Consume принимает конверты с шины и рассылает их локальным соединениям.
// Возвращается по отмене контекста или закрытию потока — и то и другое штатно.
func (c *Core) Consume(ctx context.Context) error {
	stream, err := c.bus.Subscribe(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverBus, busOpSubscribe)
		return fmt.Errorf("подписка на шину: %w", err)
	}

	// Учёт номеров живёт в этой горутине и только в ней (sequence.go).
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
				// Знание о других инстансах остаётся тем, каким было до
				// разрыва (peers.go, ADR-0044).
				c.peers.freeze()
				continue
			}
			if env.Resync {
				// Непрерывность потока не доказана, и о соединениях решает
				// resync. Следующий конверт каждой пары — новая точка отсчёта:
				// дырка за разрыв иначе сняла бы соединения ещё раз
				// (sequence.go).
				seqs.reset()
				c.resync(ctx)
				continue
			}
			if env.Resumed {
				c.replay(ctx, seqs, env.Missed)
				continue
			}
			if env.Origin == c.origin {
				// Собственная публикация: локальным соединениям она уже
				// доставлена при публикации, и второй раз ушла бы тем же
				// сокетам (FR-38).
				continue
			}
			if relay, _ := c.admit(ctx, seqs, env); relay {
				c.relay(env)
			}
		}
	}
}

// relay рассылает чужой конверт локальным соединениям его арендатора.
func (c *Core) relay(env Envelope) {
	c.metrics.Delivered(env.Tenant, c.hub.Broadcast(env.Tenant, env.Rcpt, env.Message))
}
