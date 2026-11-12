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

	ids, err := c.commit(tenantID, items, c.storeTimeout)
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

// commit фиксирует сообщения партии одной операцией в сроке limit — сроке
// операции хранилища или остатке бюджета повтора.
// Срок ставит ядро, не полагаясь на драйвер: конвейер один на арендатора, и
// зависшая операция остановила бы все его публикации. Отказ по сроку — исход
// неизвестен: фиксация могла пройти, а ответ потеряться. Паника драйвера —
// тоже: раньше её ловил net/http в горутине обработчика, а горутина конвейера
// одна на арендатора, и упавшая без перехвата роняла бы процесс.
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
	// Ошибка драйвера уходит как есть: операцию и арендатора она называет
	// сама, а арендатор ещё и атрибут записи — приставка здесь удваивала бы
	// текст (П6-12).
	return ids, err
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

// lose сообщает о сообщениях, оставшихся без mid: они не записаны и не
// разосланы никому.
func (c *Core) lose(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishError); n > 0 {
		// Недоступное хранилище теряет каждую публикацию: журнал получает одну
		// запись на окно, метрика publish_total — каждое сообщение (П6-12).
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "lose/"+tenantID,
			"публикация потеряна: mid не выдан",
			slog.String("tenant", tenantID), slog.Int("messages", n), slog.Any("error", err))
	}
}

// unknown сообщает о сообщениях с неизвестным исходом: в истории они могут
// быть, а живым подписчикам не разосланы.
func (c *Core) unknown(tenantID string, items []item, err error) {
	if n := c.report(tenantID, items, err, PublishUnknown); n > 0 {
		attrs := []slog.Attr{slog.String("tenant", tenantID), slog.Int("messages", n)}
		if mid := midString(items[0].d.msg); mid != "" {
			// mid есть только у зафиксированного сообщения, чья рассылка
			// упала; у партии с неизвестным исходом фиксации его нет.
			attrs = append(attrs, slog.String("mid", mid))
		}
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "unknown/"+tenantID,
			"публикация не разослана: исход фиксации неизвестен", append(attrs, slog.Any("error", err))...)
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

// refuse сообщает о группе источника trust, отвергнутой очередью: до выдачи
// mid, как и отказ хранилища, — и так же молчать о ней нельзя (NFR-13). Окно
// прореживания у источников своё: поток отказов браузерам по квоте
// недоверенных (ADR-0054) иначе прятал бы в том же окне отказ публикации
// портала, а её единственный след — эта запись: ответ портал не разбирает
// (ADR-0004).
//
// Отказ недоверенному — всегда отказ квоты: его порог — половина предела
// (queueRoom), и очередь, отвергнувшая его, выше половины, полна она или
// нет. Его считает ещё и свой счётчик, а publish_total{overflow} по-прежнему
// видит все отказы: разность серий — отказы порталу (СК-191).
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

// midString — mid сообщения для журнала; пустая строка, если mid ещё нет.
func midString(m *pb.OutgoingMessage) string {
	id, err := protocol.MessageIDFromBytes(m.GetId())
	if err != nil {
		return ""
	}
	return id.String()
}
