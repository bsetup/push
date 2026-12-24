package push

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Сбор живого предотвращает переполнение буфера до запуска писателя (ADR-0005).
const catchUpLimit = 1000

// Выборка может увидеть конец текущей партии без начала, ещё не разосланного; settle ждёт её целиком (ADR-0039).
func (c *Core) catchUp(
	ctx context.Context,
	tenantID string,
	refs []channel.Ref,
	cursor protocol.MessageID,
	sub *Subscription,
) error {
	live := collect(sub.Conn)
	// Паника чтения обходит stop; defer останавливает сборщик.
	defer live.halt()
	start := time.Now()
	msgs, err := c.store.Since(ctx, tenantID, refs, cursor)
	c.observeStore(StoreOpSince, start, err)
	if err == nil {
		if werr := c.settle(ctx, tenantID); werr != nil {
			err = fmt.Errorf("подписка не дождалась партии публикаций, видимой в выборке: %w", werr)
		}
	}
	early, more := live.stop()
	if err != nil {
		return fmt.Errorf("%w: арендатор %q, курсор %s: %v", ErrLastMessages, tenantID, cursor, err)
	}

	reason := incomplete(sub.Conn, more)
	switch reason {
	case CatchUpEvicted:
		c.metrics.CatchUpTruncated(reason)
		c.log.Warn("подписка вытеснена лимитом канала, пока читала историю",
			slog.String("tenant", tenantID), slog.String("cursor", cursor.String()))
		return fmt.Errorf("%w: арендатор %q, курсор %s", ErrEvicted, tenantID, cursor)
	case CatchUpResync:
		// История может содержать конец партии без потерянного начала; при Resync возвращается только курсор.
		c.metrics.CatchUpTruncated(reason)
		sub.Backlog, sub.seen = merge(nil, nil, cursor)
		return nil
	}

	sub.Backlog, sub.seen = merge(msgs, early, cursor)
	if reason != "" {
		last := trim(sub, early, cursor)
		c.metrics.CatchUpTruncated(reason)
		c.log.Warn("докачка обрезана: живое за время чтения истории собрано не целиком",
			slog.String("tenant", tenantID), slog.String("cursor", cursor.String()),
			slog.String("reason", reason), slog.Int("collected", len(early)),
			slog.String("last", midString(last)), slog.Int("backlog", len(sub.Backlog)))
	}
	return nil
}

func incomplete(conn *hub.Conn, more bool) string {
	switch conn.Reason() { //nolint:exhaustive // прочие причины живое не обрывают, решает предел списка
	case hub.ReasonEvicted:
		return CatchUpEvicted
	case hub.ReasonOverflow:
		return CatchUpOverflow
	case hub.ReasonResync:
		return CatchUpResync
	}
	if more {
		return CatchUpLimit
	}
	return ""
}

// merge дописывает и сортирует срез msgs на месте: Store.Since передаёт его ядру.
func merge(msgs, early []*pb.OutgoingMessage, cursor protocol.MessageID) ([]*pb.OutgoingMessage, map[string]struct{}) {
	seen := make(map[string]struct{}, len(msgs)+1)
	seen[string(cursor.Bytes())] = struct{}{}
	for _, m := range msgs {
		seen[string(m.GetId())] = struct{}{}
	}
	backlog := msgs
	added := false
	for _, m := range early {
		if _, dup := seen[string(m.GetId())]; !dup {
			backlog = append(backlog, m)
			added = true
		}
	}
	if added {
		// Живое может предшествовать последнему mid выборки; курсор ответа берётся из последнего события.
		slices.SortStableFunc(backlog, func(a, b *pb.OutgoingMessage) int {
			return bytes.Compare(a.GetId(), b.GetId())
		})
	}
	return backlog, seen
}

// trim оставляет полный префикс до последнего собранного mid; повтор без продвижения мог бы не закончиться.
func trim(sub *Subscription, early []*pb.OutgoingMessage, cursor protocol.MessageID) *pb.OutgoingMessage {
	limit := cursor.Bytes()
	var last *pb.OutgoingMessage
	for _, m := range early {
		if bytes.Compare(m.GetId(), limit) > 0 {
			limit, last = m.GetId(), m
		}
	}
	kept := sub.Backlog[:0:0]
	for _, m := range sub.Backlog {
		if bytes.Compare(m.GetId(), limit) <= 0 {
			kept = append(kept, m)
			continue
		}
		delete(sub.seen, string(m.GetId()))
	}
	sub.Backlog = kept
	return last
}

type collector struct {
	conn *hub.Conn
	done chan struct{}
	got  chan []*pb.OutgoingMessage
	once sync.Once
}

func collect(conn *hub.Conn) *collector {
	k := &collector{conn: conn, done: make(chan struct{}), got: make(chan []*pb.OutgoingMessage, 1)}
	go func() {
		var early []*pb.OutgoingMessage
		for len(early) < catchUpLimit {
			select {
			case <-conn.Ready():
				early = k.drain(early)
			case <-k.done:
				// При одновременных done и Ready select может выбрать остановку, поэтому буфер дочитывается.
				k.got <- k.drain(early)
				return
			}
		}
		<-k.done
		k.got <- early
	}()
	return k
}

func (k *collector) drain(early []*pb.OutgoingMessage) []*pb.OutgoingMessage {
	for len(early) < catchUpLimit {
		o := k.conn.Take()
		if o == nil {
			return early
		}
		k.conn.Release(o)
		early = append(early, o.Message)
	}
	return early
}

func (k *collector) stop() ([]*pb.OutgoingMessage, bool) {
	k.halt()
	early := <-k.got
	return early, len(early) >= catchUpLimit && k.conn.Queued() > 0
}

func (k *collector) halt() { k.once.Do(func() { close(k.done) }) }
