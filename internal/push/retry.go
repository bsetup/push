package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

const defaultRetryBudget = 5 * time.Second

func (c *Core) retry(tenantID string, items []item, cause error) {
	c.repeats.Log(context.Background(), c.log, slog.LevelWarn, "retry/"+tenantID,
		"партия публикаций отказала: повтор по одному",
		slog.String("tenant", tenantID), slog.Int("messages", len(items)), slog.Any("error", cause))
	budget := c.storeTimeout
	if budget <= 0 {
		budget = defaultRetryBudget
	}
	deadline := time.Now().Add(budget)
	for i, it := range items {
		left := time.Until(deadline)
		if left <= 0 {
			c.stopRetry(tenantID, items[i:], fmt.Sprintf("бюджет %s исчерпан", budget), cause)
			return
		}
		limit := left
		if c.storeTimeout > 0 && c.storeTimeout < limit {
			limit = c.storeTimeout
		}
		ids, err := c.commit(tenantID, items[i:i+1], limit)
		switch {
		case err == nil:
			c.deliver(tenantID, it, ids[0])
		case errors.Is(err, ErrUncertain):
			c.unknown(tenantID, items[i:i+1], err)
			reason := "исход фиксации неизвестен, хранилище не отвечает"
			if !time.Now().Before(deadline) {
				// go-redis может вернуть сетевой таймаут вместо
				// context.DeadlineExceeded, поэтому бюджет проверяется по часам.
				reason = fmt.Sprintf("бюджет %s исчерпан на неизвестном исходе", budget)
			}
			c.stopRetry(tenantID, items[i+1:], reason, err)
			return
		default:
			c.lose(tenantID, items[i:i+1], err)
			cause = err
		}
	}
}

func (c *Core) stopRetry(tenantID string, rest []item, reason string, last error) {
	if len(rest) == 0 {
		return
	}
	c.repeats.Log(context.Background(), c.log, slog.LevelWarn, "retry-stop/"+tenantID,
		"повтор по одному остановлен", slog.String("tenant", tenantID), slog.String("reason", reason),
		slog.Int("messages", len(rest)), slog.Any("error", last))
	c.lose(tenantID, rest, fmt.Errorf("повтор по одному остановлен: %s", reason))
}
