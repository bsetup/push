package transport

import (
	"context"
	"time"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

const defaultBatchWindow = 400 * time.Millisecond

type pendingItem struct {
	out   *protocol.Outgoing
	reply *pb.Response
}

func (it pendingItem) size() int64 {
	if it.out != nil {
		return it.out.Size()
	}
	return int64(protoSize(it.reply))
}

func (w *wsSession) write(ctx context.Context, backlog []*pb.OutgoingMessage) {
	var (
		pending []pendingItem
		held    int64
		timer   *time.Timer

		window <-chan time.Time
	)
	flushAt := w.srv.core.Hub().BufferBytes() / 2

	writes, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	stopAbort := context.AfterFunc(w.conn.Context(), func() {
		if w.conn.Reason() == hub.ReasonOverflow {
			abort()
		}
	})
	defer stopAbort()
	w.writes = writes

	defer func() {
		if timer != nil {
			timer.Stop()
		}
		w.release(pending)
		// Закрытие сокета освобождает читателя, ожидающего кадр.
		_ = w.sock.CloseNow()
	}()

	flushWithin := func(limit time.Duration) bool {
		batch := pending
		pending, held = nil, 0
		defer w.release(batch)
		return w.dispatch(batch, limit)
	}
	flush := func() bool { return flushWithin(w.srv.wsWriteTimeout) }
	// Иначе эфемерные сообщения из окна и очереди теряются навсегда.
	last := func() {
		pending = w.takeQueued(pending)
		if len(pending) > 0 {
			flushWithin(w.srv.closeGrace)
		}
	}
	send := func(it pendingItem) bool {
		if window != nil {
			pending = append(pending, it)
			held += it.size()
			if held >= flushAt {
				return flush()
			}
			return true
		}
		ok := w.dispatch([]pendingItem{it}, w.srv.wsWriteTimeout)
		w.release([]pendingItem{it})
		if !ok {
			return false
		}
		timer = time.NewTimer(defaultBatchWindow)
		window = timer.C
		return true
	}

	if len(backlog) > 0 {
		if !w.dispatch([]pendingItem{{reply: outgoingResponse(backlog)}}, w.srv.wsWriteTimeout) {
			return
		}
		timer = time.NewTimer(defaultBatchWindow)
		window = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			if shuttingDown(w.rq.http.Context()) {
				last()
			}
			w.closeOnContext()
			return

		case <-w.conn.Done():
			// Новое соединение зарегистрировано позже и не получит сообщения,
			// уже ожидавшие в очереди вытесненного (ADR-0043).
			if w.conn.Reason() == hub.ReasonEvicted {
				last()
			}
			w.closeReason(w.conn.Reason())
			return

		case <-w.conn.Ready():
			o := w.conn.Take()
			if o == nil {
				continue
			}
			if w.conn.Reason() == hub.ReasonResync {
				// select может выбрать готовое сообщение уже после снятия для resync.
				w.conn.Release(o)
				continue
			}
			if w.seen(o.Message) {
				// Соединение зарегистрировано до чтения истории, поэтому возможен дубль (ADR-0039).
				w.conn.Release(o)
				continue
			}
			if !send(pendingItem{out: o}) {
				return
			}

		case resp := <-w.replies:
			if !send(pendingItem{reply: resp}) {
				return
			}

		case <-window:
			timer, window = nil, nil
			if len(pending) == 0 {
				continue
			}
			if !flush() {
				return
			}
		}
	}
}

func (w *wsSession) takeQueued(pending []pendingItem) []pendingItem {
	for {
		o := w.conn.Take()
		if o == nil {
			return pending
		}
		if w.seen(o.Message) {
			w.conn.Release(o)
			continue
		}
		pending = append(pending, pendingItem{out: o})
	}
}

func (w *wsSession) release(items []pendingItem) {
	for _, it := range items {
		if it.out != nil {
			w.conn.Release(it.out)
		}
	}
}

func outgoingResponse(msgs []*pb.OutgoingMessage) *pb.Response {
	return &pb.Response{Command: &pb.Response_OutgoingMessages{
		OutgoingMessages: &pb.OutgoingMessagesResponse{Messages: msgs},
	}}
}
