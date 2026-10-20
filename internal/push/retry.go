package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Повтор партии по одному сообщению (ADR-0040).

// defaultRetryBudget — бюджет времени фазы повтора по одному, когда срок
// операции хранилища не задан (ADR-0040). Обычно бюджет — сам этот срок.
const defaultRetryBudget = 5 * time.Second

// retry повторяет партию, отказавшую определённо, по одному сообщению в
// порядке очереди (ADR-0040). Определённый отказ сообщения — оно ядовитое:
// свой отказ, и повтор идёт дальше, соседей по партии оно не уносит. Отказ
// партии означает, что она не зафиксирована, поэтому mid повтора не
// столкнутся с её строками и пойдут в том же порядке (I1).
//
// Повтор останавливается на неизвестном исходе — хранилище не отвечает, и
// следующее сообщение ждало бы тот же срок, — и по исчерпании бюджета: срока
// операции хранилища на всю фазу повтора. Каждый повтор ограничен остатком
// бюджета, поэтому партия с повтором занимает конвейер, издателя и подписки с
// курсором не дольше двух сроков операции. Неповторённый остаток не
// зафиксирован — исход error.
func (c *Core) retry(tenantID string, items []item, cause error) {
	c.log.Warn("партия публикаций отказала: повтор по одному",
		slog.String("tenant", tenantID), slog.Int("messages", len(items)), slog.Any("error", cause))
	budget := c.storeTimeout
	if budget <= 0 {
		budget = defaultRetryBudget
	}
	deadline := time.Now().Add(budget)
	for i, it := range items {
		left := time.Until(deadline)
		if left <= 0 {
			c.lose(tenantID, items[i:],
				fmt.Errorf("повтор по одному остановлен: бюджет %s исчерпан, последний отказ: %w", budget, cause))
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
			if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(deadline) {
				// Повтор оборвал срок, и бюджет к этому моменту кончился:
				// остановил его бюджет, а не отказ хранилища посреди срока.
				reason = fmt.Sprintf("бюджет %s исчерпан на неизвестном исходе", budget)
			}
			if rest := items[i+1:]; len(rest) > 0 {
				c.lose(tenantID, rest, fmt.Errorf("повтор по одному остановлен: %s: %w", reason, err))
			}
			return
		default:
			c.lose(tenantID, items[i:i+1], err)
			cause = err
		}
	}
}
