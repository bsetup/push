package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

type SubscribeRequest struct {
	Tenant *tenant.Tenant
	Refs   []channel.Ref

	// Cursor: nil не запрашивает историю; нулевой mid запрашивает её
	// с начала (connection.js:53-54).
	Cursor *protocol.MessageID
}

type Subscription struct {
	Backlog []*pb.OutgoingMessage
	Conn    *hub.Conn

	seen map[string]struct{}
}

// Seen проверяет точное множество: меньший mid другого инстанса
// может прийти позднее (ADR-0039).
func (s *Subscription) Seen(m *pb.OutgoingMessage) bool {
	_, ok := s.seen[string(m.GetId())]
	return ok
}

func (c *Core) Subscribe(ctx context.Context, req SubscribeRequest) (*Subscription, error) {
	if req.Tenant == nil {
		return nil, errors.New("арендатор запроса не определён")
	}
	if len(req.Refs) == 0 {
		return nil, fmt.Errorf("%w: подписка без каналов", channel.ErrWrongChannelID)
	}
	limits := c.limitsOf(req.Tenant)
	if len(req.Refs) > limits.MaxChannelsPerRequest {
		return nil, fmt.Errorf("%w: %d в CHANNEL_ID подписки при пределе %d",
			ErrTooManyChannels, len(req.Refs), limits.MaxChannelsPerRequest)
	}
	refs := uniqueRefs(req.Refs)

	if req.Cursor != nil {
		if err := c.settle(ctx, req.Tenant.ID); err != nil {
			return nil, fmt.Errorf("%w: подписка с курсором %s не дождалась партии публикаций: %v",
				ErrLastMessages, *req.Cursor, err)
		}
	}
	// Регистрация до чтения истории исключает окно потери сообщений
	// между выборкой и подпиской (ADR-0039).
	sub := &Subscription{Conn: c.hub.Add(req.Tenant.ID, refs, limits.MaxConnPerChannel)}
	// При отказе или панике транспорт не получит соединение,
	// поэтому снимаем его здесь.
	subscribed := false
	defer func() {
		if !subscribed {
			c.hub.Remove(sub.Conn)
		}
	}()
	if req.Cursor != nil {
		if err := c.catchUp(ctx, req.Tenant.ID, refs, *req.Cursor, sub); err != nil {
			return nil, err
		}
	}
	c.touchOrLog(ctx, req.Tenant.ID, refs)
	subscribed = true
	return sub, nil
}

// settle ждёт текущую партию: иначе подписка с её последним mid
// могла бы получить живьём более ранний mid (ADR-0040).
func (c *Core) settle(ctx context.Context, tenantID string) error {
	c.linesMu.Lock()
	l := c.lines[tenantID]
	c.linesMu.Unlock()
	if l == nil {
		return nil
	}
	l.mu.Lock()
	part, busy := l.part, l.busy
	l.mu.Unlock()
	if !busy || part == nil {
		return nil
	}
	select {
	case <-part:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func uniqueRefs(refs []channel.Ref) []channel.Ref {
	if len(refs) < 2 {
		return refs
	}
	seen := make(map[channel.Ref]struct{}, len(refs))
	out := make([]channel.Ref, 0, len(refs))
	for _, r := range refs {
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}

// LastID возвращает прочитанный mid даже при ошибке settle:
// транспорт использует его при остановке вместо пустого курсора.
func (c *Core) LastID(ctx context.Context, tn *tenant.Tenant, refs []channel.Ref) (protocol.MessageID, error) {
	if tn == nil {
		return protocol.MessageID{}, errors.New("арендатор запроса не определён")
	}
	start := time.Now()
	id, err := c.store.LastID(ctx, tn.ID, refs)
	c.observeStore(StoreOpLastID, start, err)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("%w: арендатор %q, каналов %d: %v", ErrLastMessages, tn.ID, len(refs), err)
	}
	if werr := c.settle(ctx, tn.ID); werr != nil {
		return id, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии публикаций, видимой в нём: %v",
			ErrLastMessages, tn.ID, len(refs), werr)
	}
	return id, nil
}

func (c *Core) Unsubscribe(conn *hub.Conn) {
	if conn == nil {
		return
	}
	c.hub.Remove(conn)
}

func (c *Core) Touch(ctx context.Context, conn *hub.Conn) error {
	if conn == nil {
		return nil
	}
	return c.touchRefs(ctx, conn.Tenant(), conn.Refs())
}

func (c *Core) touchRefs(ctx context.Context, tenantID string, refs []channel.Ref) error {
	err := c.presence.Touch(ctx, tenantID, refs)
	if err != nil {
		c.metrics.DriverFailed(DriverPresence, presenceOpTouch)
	}
	return err
}

func (c *Core) touchOrLog(ctx context.Context, tenantID string, refs []channel.Ref) {
	if err := c.touchRefs(ctx, tenantID, refs); err != nil {
		c.repeats.Log(ctx, c.log, slog.LevelError, "presence-touch/"+tenantID, "метки присутствия не обновлены",
			slog.String("tenant", tenantID), slog.Int("channels", len(refs)), slog.Any("error", err))
	}
}
