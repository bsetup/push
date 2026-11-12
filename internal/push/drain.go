package push

import (
	"context"
	"fmt"
)

// Остановка дожидается конвейеров публикаций и очередей шины (ADR-0039).

// Drain дожидается, пока опустеют конвейеры и очереди шины всех арендаторов.
// Остановке это нужно ради групп, чей ожидающий ушёл раньше исполнения, и ради
// конвертов, ещё не ушедших на шину: закрыть драйверы под ними значило бы
// потерять уже принятые публикации. Срок вышел — отказ называет, чья очередь
// не опустела: у конвейера это сообщения (висит хранилище), у очереди шины —
// конверты остальным инстансам (висит шина), и разбирать их надо по-разному.
func (c *Core) Drain(ctx context.Context) error {
	for {
		what, idle := c.busyLine()
		if idle == nil {
			what, idle = c.busyCourier()
		}
		if idle == nil {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return fmt.Errorf("%s не опустела к сроку: %w", what, ctx.Err())
		}
	}
}

// busyLine — какой-нибудь занятый конвейер: его имя для отказа и сигнал
// простоя, или nil.
func (c *Core) busyLine() (string, <-chan struct{}) {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	for tenantID, l := range c.lines {
		l.mu.Lock()
		busy, idle, queued := l.busy, l.idle, l.msgs
		l.mu.Unlock()
		if busy {
			return fmt.Sprintf(
				"очередь конвейера публикаций арендатора %q (сообщений: %d; висит хранилище)",
				tenantID,
				queued,
			), idle
		}
	}
	return "", nil
}
