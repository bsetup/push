package push

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// По сроку Drain необратимо прекращает повторы и сбрасывает очереди отправителей (ADR-0080).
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
			c.abandonCouriers()
			return fmt.Errorf("%s не опустела к сроку: %w", what, ctx.Err())
		}
	}
}

// Очереди сбрасываются до отмены, чтобы отправитель не посчитал пачку повторно.
// Отмену попытки драйвер может не услышать, поэтому сброс фиксируется до выхода Drain.
func (c *Core) abandonCouriers() {
	c.linesMu.Lock()
	couriers := make([]*courier, 0, len(c.couriers))
	for _, k := range c.couriers {
		couriers = append(couriers, k)
	}
	c.linesMu.Unlock()

	total := 0
	var tenants []string
	for _, k := range couriers {
		k.mu.Lock()
		n := k.dropQueue()
		if n > 0 {
			c.metrics.BusQueue(k.tenant, 0)
		}
		k.mu.Unlock()
		if n > 0 {
			total += n
			tenants = append(tenants, k.tenant)
		}
	}
	c.giveUp()
	if total == 0 {
		return
	}
	c.metrics.BusUnsent(BusUnsentShutdown, total)
	slices.Sort(tenants)
	named := tenants[:min(len(tenants), abandonedNamed)]
	c.log.Error(abandonedRecord, slog.Int("envelopes", total), slog.Int("tenants", len(tenants)),
		slog.String("tenant", strings.Join(named, ",")))
}

// Список арендаторов ограничен, чтобы запись оставалась небольшой.
const abandonedNamed = 5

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
