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
				// Повтор кончился вместе с бюджетом: его оборвал бюджет, а не
				// отказ хранилища посреди срока. Судят часы, а не тип ошибки:
				// go-redis на сроке отдаёт сетевой таймаут сокета, а не
				// context.DeadlineExceeded.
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

// stopRetry сообщает об остановке повтора: отдельной записью с причиной —
// записи о потерях прореживаются по арендатору, и причина остановки среди них
// терялась бы, — и потерей неповторённого остатка: он не зафиксирован.
func (c *Core) stopRetry(tenantID string, rest []item, reason string, last error) {
	if len(rest) == 0 {
		return
	}
	c.repeats.Log(context.Background(), c.log, slog.LevelWarn, "retry-stop/"+tenantID,
		"повтор по одному остановлен", slog.String("tenant", tenantID), slog.String("reason", reason),
		slog.Int("messages", len(rest)), slog.Any("error", last))
	c.lose(tenantID, rest, fmt.Errorf("повтор по одному остановлен: %s", reason))
}
