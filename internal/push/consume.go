package push

import (
	"context"
	"fmt"
)

// Приём с межинстансной шины: рассылка чужих конвертов локальным соединениям
// и реакция на разрыв подписки (ADR-0044).

// Consume принимает конверты с шины и рассылает их локальным соединениям.
// Возвращается по отмене контекста или закрытию потока — и то и другое штатно.
func (c *Core) Consume(ctx context.Context) error {
	stream, err := c.bus.Subscribe(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverBus, busOpSubscribe)
		return fmt.Errorf("подписка на шину: %w", err)
	}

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
				// разрыва: реестр, прочитанный в разрыве, мог быть стёрт тем же
				// сбоем (peers.go, ADR-0044).
				c.peers.freeze()
				continue
			}
			if env.Resync {
				c.resync(ctx)
				continue
			}
			if env.Origin == c.origin {
				// Собственная публикация: локальным соединениям она уже
				// доставлена при публикации, и второй раз ушла бы тем же
				// сокетам (FR-38).
				continue
			}
			c.metrics.Delivered(env.Tenant, c.hub.Broadcast(env.Tenant, env.Rcpt, env.Message))
		}
	}
}
