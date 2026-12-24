package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

type item struct {
	g *group
	d draft
}

// runGuarded перехватывает паники вне commit и deliver, освобождая ожидающих.
func (c *Core) runGuarded(tenantID string, part []*group) {
	defer func() {
		if p := recover(); p != nil {
			err := fmt.Errorf("паника при исполнении партии: %v", p)
			c.log.Error("исполнение публикации упало с паникой",
				slog.String("tenant", tenantID), slog.String("panic", fmt.Sprint(p)), slog.String("stack", stack()))
			for _, g := range part {
				g.fail(err)
			}
		}
	}()
	c.runPart(tenantID, part)
}

// Без выданного хранилищем mid клиент не сможет безопасно докачать сообщение (ADR-0002).
func (c *Core) runPart(tenantID string, part []*group) {
	var items []item
	for _, g := range part {
		for _, d := range g.drafts {
			items = append(items, item{g: g, d: d})
		}
	}

	ids, err := c.commit(tenantID, items, c.storeTimeout)
	switch {
	case err == nil:
		for i, it := range items {
			c.deliver(tenantID, it, ids[i])
		}
	case errors.Is(err, ErrUncertain):
		c.unknown(tenantID, items, err)
	case len(items) == 1:
		c.lose(tenantID, items, err)
	default:
		c.retry(tenantID, items, err)
	}
}

// Срок не даёт зависшему хранилищу остановить конвейер; паника означает неизвестный исход.
func (c *Core) commit(tenantID string, items []item, limit time.Duration) (ids []protocol.MessageID, err error) {
	ctx, cancel := opContext(limit)
	defer cancel()
	drafts := make([]Draft, len(items))
	for i, it := range items {
		drafts[i] = Draft{Message: it.d.msg, Rcpt: it.d.rcpt}
	}
	start := time.Now()
	defer func() {
		if p := recover(); p != nil {
			c.log.Error("фиксация партии упала с паникой",
				slog.String("tenant", tenantID), slog.String("panic", fmt.Sprint(p)), slog.String("stack", stack()))
			ids, err = nil, fmt.Errorf("%w: паника при фиксации партии: %v", ErrUncertain, p)
		}
		c.observeStore(StoreOpCommit, start, err)
	}()
	ids, err = c.store.Commit(ctx, tenantID, drafts)
	switch {
	case err == nil && len(ids) != len(drafts):
		err = fmt.Errorf("%w: хранилище выдало %d mid на партию из %d", ErrUncertain, len(ids), len(drafts))
	case err != nil && !errors.Is(err, ErrUncertain) &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil):
		err = fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return ids, err
}

// Номер выдаётся до рассылки, чтобы при панике приёмник заметил потерянный конверт (ADR-0080).
func (c *Core) deliver(tenantID string, it item, id protocol.MessageID) {
	defer func() {
		if p := recover(); p != nil {
			c.log.Error("рассылка публикации упала с паникой",
				slog.String("tenant", tenantID), slog.String("panic", fmt.Sprint(p)), slog.String("stack", stack()))
			c.unknown(tenantID, []item{it}, fmt.Errorf("паника при рассылке: %v", p))
		}
	}()
	it.d.msg.Id = id.Bytes()
	it.d.msg.Created = createdSeconds(id)
	if it.d.restart {
		it.g.sent += c.hub.BroadcastTenant(tenantID, it.d.msg)
		return
	}
	env := Envelope{Origin: c.origin, Tenant: tenantID, Rcpt: it.d.rcpt, Message: it.d.msg}
	env.Seq = c.nextSeq(tenantID)
	sent := c.hub.Broadcast(tenantID, it.d.rcpt, it.d.msg)
	it.g.sent += sent
	c.metrics.Delivered(tenantID, sent)
	c.ship(env)
	c.metrics.Published(tenantID, PublishOK)
}

func (c *Core) lose(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishError); n > 0 {
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "lose/"+tenantID,
			"публикация потеряна: mid не выдан",
			slog.String("tenant", tenantID), slog.Int("messages", n), slog.Any("error", err))
	}
}

func (c *Core) unknown(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishUnknown); n > 0 {
		attrs := []slog.Attr{slog.String("tenant", tenantID), slog.Int("messages", n)}
		if mid := midString(items[0].d.msg); mid != "" {
			// mid есть после фиксации при сбое рассылки, но не при неизвестном исходе фиксации.
			attrs = append(attrs, slog.String("mid", mid))
		}
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "unknown/"+tenantID,
			"публикация не разослана: исход фиксации неизвестен", append(attrs, slog.Any("error", err))...)
	}
}

func (c *Core) report(tenantID string, items []item, err error, result string) int {
	n := 0
	for _, it := range items {
		it.g.fail(err)
		if it.d.restart {
			c.log.Error("предупреждение об остановке не разослано",
				slog.String("tenant", tenantID), slog.Any("error", err))
			continue
		}
		c.metrics.Published(tenantID, result)
		n++
	}
	return n
}

// Отказы недоверенных не должны скрывать отказ портала: окна журнала разделены по trust.
func (c *Core) refuse(tenantID string, trust Trust, g *group, err error) {
	for range g.drafts {
		c.metrics.Published(tenantID, PublishOverflow)
		if trust == Untrusted {
			c.metrics.UntrustedOverflow(tenantID)
		}
	}
	c.repeats.Log(context.Background(), c.log, slog.LevelError, "refuse/"+trust.String()+"/"+tenantID,
		"публикация отвергнута до выдачи mid",
		slog.String("tenant", tenantID), slog.String("trust", trust.String()),
		slog.Int("messages", len(g.drafts)), slog.Any("error", err))
}

func midString(m *pb.OutgoingMessage) string {
	id, err := protocol.MessageIDFromBytes(m.GetId())
	if err != nil {
		return ""
	}
	return id.String()
}
