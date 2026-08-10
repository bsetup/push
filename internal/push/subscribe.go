package push

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

// SubscribeRequest — запрос подписки: разобранный CHANNEL_ID и курсор докачки.
// Подписи каналов проверены при разборе (FR-06), арендатор определён — ядру
// остаются история, реестр и присутствие.
type SubscribeRequest struct {
	Tenant *tenant.Tenant
	Refs   []channel.Ref

	// Cursor — mid из query. Нулевой означает «курсора нет»: клиент
	// подписывается с нуля и историю не запрашивает.
	Cursor protocol.MessageID
}

// Subscription — результат подписки: накопленное по курсору и живое
// соединение в реестре. Что с ними делать, решает транспорт: long-polling
// отдаёт накопленное и закрывается, WebSocket отправляет его и продолжает
// слушать (docs/compatibility.md §1.5). Соединение регистрируется всегда — как
// и adapter.add оригинала, вызываемый после отдачи истории.
type Subscription struct {
	Backlog []*pb.OutgoingMessage
	Conn    *hub.Conn
}

// Subscribe подключает соединение к каналам подписки
// (docs/architecture.md §7.2).
func (c *Core) Subscribe(ctx context.Context, req SubscribeRequest) (*Subscription, error) {
	if req.Tenant == nil {
		return nil, fmt.Errorf("арендатор запроса не определён")
	}
	if len(req.Refs) == 0 {
		// Тот же код, что у ошибки разбора: клиенту нет разницы, пустым
		// пришёл список или неразбираемым (4010).
		return nil, fmt.Errorf("%w: подписка без каналов", channel.ErrWrongChannelID)
	}

	sub := &Subscription{}
	if !req.Cursor.IsZero() {
		start := time.Now()
		msgs, err := c.store.Since(ctx, req.Tenant.ID, req.Refs, req.Cursor)
		c.observeStore(StoreOpSince, start, err)
		if err != nil {
			// Отказ чтения истории виден клиенту — в отличие от отказа записи
			// при публикации, о котором издатель не узнаёт (ADR-0004).
			return nil, fmt.Errorf("%w: арендатор %q, курсор %s: %v", ErrLastMessages, req.Tenant.ID, req.Cursor, err)
		}
		sub.Backlog = msgs
	}

	sub.Conn = c.hub.Add(req.Tenant.ID, req.Refs, c.limitsOf(req.Tenant).MaxConnPerChannel)
	c.touch(ctx, req.Tenant.ID, req.Refs)
	return sub, nil
}

// LastID — последний идентификатор каналов подписки: значение заголовка
// Last-Message-Id, которое long-polling отдаёт по таймауту запроса без курсора
// (FR-13). Пустая история даёт нулевой идентификатор, а не отказ, — заголовок в
// этом случае уходит пустой строкой.
//
// Метод существует ради транспорта: ссылки на Store у него нет и быть не должно
// (NFR-12), а отказ чтения обязан прийти клиенту тем же кодом 4011, что и отказ
// докачки (docs/compatibility.md §5.2).
func (c *Core) LastID(ctx context.Context, tn *tenant.Tenant, refs []channel.Ref) (protocol.MessageID, error) {
	if tn == nil {
		return protocol.MessageID{}, fmt.Errorf("арендатор запроса не определён")
	}
	start := time.Now()
	id, err := c.store.LastID(ctx, tn.ID, refs)
	c.observeStore(StoreOpLastID, start, err)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("%w: арендатор %q, каналов %d: %v", ErrLastMessages, tn.ID, len(refs), err)
	}
	return id, nil
}

// Unsubscribe снимает соединение с учёта: запрос завершился или клиент ушёл.
func (c *Core) Unsubscribe(conn *hub.Conn) {
	if conn == nil {
		return
	}
	c.hub.Remove(conn)
}

// Touch продлевает метки присутствия соединения по всем его каналам —
// вызывается на каждый входящий pong (FR-39, ADR-0009).
func (c *Core) Touch(ctx context.Context, conn *hub.Conn) error {
	if conn == nil {
		return nil
	}
	return c.touchRefs(ctx, conn.Tenant(), conn.Refs())
}

// touchRefs — единственное место, где ядро зовёт метки присутствия: оба пути,
// подписка и pong, обязаны считать отказ одинаково (NFR-13).
func (c *Core) touchRefs(ctx context.Context, tenantID string, refs []channel.Ref) error {
	err := c.presence.Touch(ctx, tenantID, refs)
	if err != nil {
		c.metrics.DriverFailed(DriverPresence, presenceOpTouch)
	}
	return err
}

// touch отмечает присутствие, не проваливая подписку: недоступный Presence
// делает channelStats неточным, но доставку не затрагивает
// (docs/architecture.md §9).
func (c *Core) touch(ctx context.Context, tenantID string, refs []channel.Ref) {
	if err := c.touchRefs(ctx, tenantID, refs); err != nil {
		c.log.Error("метки присутствия не обновлены",
			slog.String("tenant", tenantID), slog.Int("channels", len(refs)), slog.Any("error", err))
	}
}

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
