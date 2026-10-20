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

// Исполнение группы в конвейере арендатора (line.go, ADR-0039): путь одного
// сообщения от выдачи mid до шины и то, как сообщается каждый его исход.

// run исполняет группу. Без mid сообщение бесполезно клиенту — им он
// продолжит докачку, — а выдумать его в обход хранилища нельзя (ADR-0002):
// отказ выдачи теряет и это сообщение, и остаток группы, иначе каждое следующее
// ждало бы тот же срок операции того же недоступного хранилища.
func (c *Core) run(tenantID string, g *group) {
	for i, d := range g.drafts {
		g.issued, g.minted = i, false
		if err := c.issue(tenantID, g, d); err != nil {
			c.lose(tenantID, g.drafts[i:], err)
			g.err = err
			return
		}
	}
}

// runGuarded исполняет группу, переживая панику драйвера. Раньше панику в
// NextID или Append ловил net/http в горутине обработчика; горутина конвейера
// одна на арендатора, и упавшая без перехвата роняла бы процесс, а перехват без
// исхода оставил бы ожидающих без ответа. Сообщение, упавшее после выдачи
// mid, получает исход unknown — запись могла и состояться, — сообщения, mid
// не получившие, — error; конвейер идёт дальше.
func (c *Core) runGuarded(tenantID string, g *group) {
	defer func() {
		if p := recover(); p != nil {
			err := fmt.Errorf("паника при исполнении публикации: %v", p)
			c.log.Error("исполнение публикации упало с паникой",
				slog.String("tenant", tenantID), slog.String("panic", fmt.Sprint(p)),
				slog.String("stack", stack()))
			rest := g.drafts[g.issued:]
			if g.minted {
				// mid выдан, а дальше — запись, рассылка или шина —
				// упало: запись могла и состояться, исход неизвестен, как у
				// записи, не уложившейся в срок.
				c.unknown(tenantID, rest[0], err)
				rest = rest[1:]
			}
			if len(rest) > 0 {
				c.lose(tenantID, rest, err)
			}
			g.err = err
		}
	}()
	c.run(tenantID, g)
}

// issue — путь одного сообщения: mid, запись, рассылка, шина
// (docs/architecture.md §7.1).
func (c *Core) issue(tenantID string, g *group, d draft) error {
	if !d.restart {
		// Считается сообщение, дошедшее до публикации, — как у оригинала, где
		// счётчик стоит внутри publish (application.js:172-178).
		c.counters.Message(d.kind)
	}
	id, err := c.nextID(tenantID)
	if err != nil {
		return err
	}
	g.minted = true
	d.msg.Id = id.Bytes()
	d.msg.Created = createdSeconds(id)

	if d.restart {
		g.sent += c.hub.BroadcastTenant(tenantID, d.msg)
		return nil
	}

	result := PublishOK
	if d.msg.GetExpiry() > 0 {
		// Эфемерное сообщение (expiry = 0) получает mid и уходит живым
		// подписчикам, но в хранилище не попадает (FR-28).
		result = c.write(tenantID, d)
	}
	sent := c.hub.Broadcast(tenantID, d.rcpt, d.msg)
	g.sent += sent
	c.metrics.Delivered(tenantID, sent)
	// Шину конвейер не ждёт: конверт встаёт в очередь отправителя арендатора
	// (courier.go) в порядке mid и уходит своей горутиной.
	c.ship(Envelope{Origin: c.origin, Tenant: tenantID, Rcpt: d.rcpt, Message: d.msg})
	c.metrics.Published(tenantID, result)
	return nil
}

// nextID выдаёт mid в сроке операции хранилища: зависшая выдача иначе
// остановила бы все публикации арендатора.
func (c *Core) nextID(tenantID string) (protocol.MessageID, error) {
	ctx, cancel := opContext(c.storeTimeout)
	defer cancel()
	start := time.Now()
	id, err := c.store.NextID(ctx, tenantID)
	c.observeStore(StoreOpNextID, start, err)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenantID, err)
	}
	return id, nil
}

// write записывает сообщение до рассылки и возвращает исход публикации для
// метрики. mid уже выдан, поэтому отказ записи рассылку не отменяет: живые
// подписчики получат сообщение, а докачать его будет нечем.
func (c *Core) write(tenantID string, d draft) string {
	ctx, cancel := opContext(c.storeTimeout)
	defer cancel()
	start := time.Now()
	err := c.store.Append(ctx, tenantID, d.msg, d.rcpt)
	c.observeStore(StoreOpAppend, start, err)
	switch {
	case err == nil:
		return PublishOK
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		// Срок вышел, а ответа нет: запись могла и состояться — у SQL
		// фиксация могла пройти, а ответ потеряться.
		c.log.Error("запись не уложилась в срок: исход неизвестен",
			slog.String("tenant", tenantID), slog.String("mid", midString(d.msg)), slog.Any("error", err))
		return PublishUnknown
	default:
		c.log.Error("сообщение не записано в хранилище",
			slog.String("tenant", tenantID), slog.String("mid", midString(d.msg)), slog.Any("error", err))
		return PublishUnstored
	}
}

// forward отправляет конверт остальным инстансам в сроке bus.op_timeout. Отказ
// теряет межинстансную доставку, локальная уже состоялась
// (docs/architecture.md §9).
func (c *Core) forward(env Envelope) {
	ctx, cancel := opContext(c.busTimeout)
	defer cancel()
	if err := c.bus.Publish(ctx, env); err != nil {
		c.metrics.DriverFailed(DriverBus, busOpPublish)
		c.log.Error("публикация на шину не удалась",
			slog.String("tenant", env.Tenant), slog.Any("error", err))
	}
}

// lose сообщает о сообщениях, оставшихся без mid. Группа однородна: либо
// публикации, либо одно предупреждение об остановке.
func (c *Core) lose(tenantID string, rest []draft, err error) {
	if rest[0].restart {
		// Без mid команду отправлять нечем: клиент запомнил бы выдуманное
		// значение курсором сессии (ADR-0002). Молчать нельзя (NFR-13).
		c.log.Error("предупреждение об остановке не собрано",
			slog.String("tenant", tenantID), slog.Any("error", err))
		return
	}
	for range rest {
		c.metrics.Published(tenantID, PublishError)
	}
	c.log.Error("публикация потеряна: mid не выдан",
		slog.String("tenant", tenantID), slog.Int("messages", len(rest)), slog.Any("error", err))
}

// unknown сообщает о сообщении, упавшем после выдачи mid.
func (c *Core) unknown(tenantID string, d draft, err error) {
	if !d.restart {
		c.metrics.Published(tenantID, PublishUnknown)
	}
	c.log.Error("публикация упала после выдачи mid: исход неизвестен",
		slog.String("tenant", tenantID), slog.String("mid", midString(d.msg)), slog.Any("error", err))
}

// refuse сообщает о группе, отвергнутой очередью: до выдачи mid, как и отказ
// хранилища, — и так же молчать о ней нельзя (NFR-13).
func (c *Core) refuse(tenantID string, g *group, err error) {
	for range g.drafts {
		c.metrics.Published(tenantID, PublishOverflow)
	}
	c.log.Error("публикация отвергнута до выдачи mid",
		slog.String("tenant", tenantID), slog.Int("messages", len(g.drafts)), slog.Any("error", err))
}

// midString — mid сообщения для журнала.
func midString(m *pb.OutgoingMessage) string {
	id, err := protocol.MessageIDFromBytes(m.GetId())
	if err != nil {
		return ""
	}
	return id.String()
}
