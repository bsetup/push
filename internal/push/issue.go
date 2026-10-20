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

// Исполнение партии в конвейере арендатора (line.go, ADR-0039, ADR-0040):
// фиксация одной операцией хранилища, рассылка в порядке mid и то, как
// сообщается каждый исход.

// retryFailures — сколько отказов подряд останавливают повтор партии по
// одному: одно отказавшее сообщение — ядовитое, два подряд — хранилище,
// отказывающее всем, и повтор по одному стоил бы срока операции на каждое
// (ADR-0040).
const retryFailures = 2

// item — сообщение партии вместе с группой, которой оно принадлежит.
type item struct {
	g *group
	d draft
}

// runGuarded — последний рубеж: фиксация и рассылка перехватывают панику
// сами, а паника где-то ещё не роняет процесс и не оставляет ожидающих без
// ответа — у них отказ, в журнале запись со стеком.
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

// runPart исполняет партию. Без mid сообщение бесполезно клиенту — им он
// продолжит докачку, — а выдумать его в обход хранилища нельзя (ADR-0002).
func (c *Core) runPart(tenantID string, part []*group) {
	var items []item
	for _, g := range part {
		for _, d := range g.drafts {
			items = append(items, item{g: g, d: d})
			if !d.restart {
				// Считается сообщение, дошедшее до публикации, — как у
				// оригинала, где счётчик стоит внутри publish
				// (application.js:172-178).
				c.counters.Message(d.kind)
			}
		}
	}

	ids, err := c.commit(tenantID, items)
	switch {
	case err == nil:
		for i, it := range items {
			c.deliver(tenantID, it, ids[i])
		}
	case errors.Is(err, ErrUncertain):
		// Повтор выдал бы тем же сообщениям новые mid, и в истории они
		// оказались бы дважды; разослать нечем — mid неизвестны.
		c.unknown(tenantID, items, err)
	case len(items) == 1:
		c.lose(tenantID, items, err)
	default:
		c.retry(tenantID, items, err)
	}
}

// retry повторяет партию, отказавшую определённо, по одному сообщению в
// порядке очереди: ядовитое сообщение получает свой отказ, а не уносит соседей
// по партии. Отказ — партия не зафиксирована, поэтому mid повтора не
// столкнутся с её строками и пойдут в том же порядке (I1).
func (c *Core) retry(tenantID string, items []item, cause error) {
	c.log.Warn("партия публикаций отказала: повтор по одному",
		slog.String("tenant", tenantID), slog.Int("messages", len(items)), slog.Any("error", cause))
	failed := 0
	for i, it := range items {
		if failed == retryFailures {
			c.lose(tenantID, items[i:], fmt.Errorf("повтор по одному остановлен после %d отказов подряд: %w", failed, cause))
			return
		}
		ids, err := c.commit(tenantID, items[i:i+1])
		switch {
		case err == nil:
			failed = 0
			c.deliver(tenantID, it, ids[0])
		case errors.Is(err, ErrUncertain):
			failed++
			c.unknown(tenantID, items[i:i+1], err)
		default:
			failed++
			c.lose(tenantID, items[i:i+1], err)
		}
		cause = err
	}
}

// commit фиксирует сообщения партии одной операцией в сроке хранилища.
// Срок ставит ядро, не полагаясь на драйвер: конвейер один на арендатора, и
// зависшая операция остановила бы все его публикации. Отказ по сроку — исход
// неизвестен: фиксация могла пройти, а ответ потеряться. Паника драйвера —
// тоже: раньше её ловил net/http в горутине обработчика, а горутина конвейера
// одна на арендатора, и упавшая без перехвата роняла бы процесс.
func (c *Core) commit(tenantID string, items []item) (ids []protocol.MessageID, err error) {
	ctx, cancel := opContext(c.storeTimeout)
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
	if err != nil {
		return nil, fmt.Errorf("фиксация партии арендатора %q: %w", tenantID, err)
	}
	return ids, nil
}

// deliver рассылает зафиксированное сообщение: локальным соединениям, затем
// конверт в очередь шины — в порядке mid (courier.go). Паника здесь — исход
// unknown у этого сообщения: в истории оно есть, а дошло ли до подписчиков —
// неизвестно; следующие сообщения партии расходятся дальше.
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
	sent := c.hub.Broadcast(tenantID, it.d.rcpt, it.d.msg)
	it.g.sent += sent
	c.metrics.Delivered(tenantID, sent)
	c.ship(Envelope{Origin: c.origin, Tenant: tenantID, Rcpt: it.d.rcpt, Message: it.d.msg})
	c.metrics.Published(tenantID, PublishOK)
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

// lose сообщает о сообщениях, оставшихся без mid: они не записаны и не
// разосланы никому.
func (c *Core) lose(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishError); n > 0 {
		c.log.Error("публикация потеряна: mid не выдан",
			slog.String("tenant", tenantID), slog.Int("messages", n), slog.Any("error", err))
	}
}

// unknown сообщает о сообщениях с неизвестным исходом: в истории они могут
// быть, а живым подписчикам не разосланы.
func (c *Core) unknown(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishUnknown); n > 0 {
		c.log.Error("публикация не разослана: исход фиксации неизвестен",
			slog.String("tenant", tenantID), slog.Int("messages", n),
			slog.String("mid", midString(items[0].d.msg)), slog.Any("error", err))
	}
}

// report отдаёт отказ группам, считает исход публикаций и возвращает их число.
// SERVER_RESTART публикацией не считается: без mid команду отправлять нечем —
// клиент запомнил бы выдуманное значение курсором сессии (ADR-0002), — и
// молчать о нём нельзя (NFR-13).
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

// refuse сообщает о группе, отвергнутой очередью: до выдачи mid, как и отказ
// хранилища, — и так же молчать о ней нельзя (NFR-13).
func (c *Core) refuse(tenantID string, g *group, err error) {
	for range g.drafts {
		c.metrics.Published(tenantID, PublishOverflow)
	}
	c.log.Error("публикация отвергнута до выдачи mid",
		slog.String("tenant", tenantID), slog.Int("messages", len(g.drafts)), slog.Any("error", err))
}

// midString — mid сообщения для журнала; пустая строка, если mid ещё нет.
func midString(m *pb.OutgoingMessage) string {
	id, err := protocol.MessageIDFromBytes(m.GetId())
	if err != nil {
		return ""
	}
	return id.String()
}
