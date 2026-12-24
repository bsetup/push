package transport

import (
	"context"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func (s *Server) handleSubscribe(w http.ResponseWriter, rq *request) error {
	channels, mid := rq.takeSubscription()
	refs, err := rq.tenant.Verifier().ParseChannelID(channels, true)
	if err != nil {
		return err
	}

	cursor := s.parseCursor(rq, mid, TransportPolling)

	sub, err := s.core.Subscribe(rq.http.Context(), push.SubscribeRequest{
		Tenant: rq.tenant, Refs: refs, Cursor: cursor,
	})
	if err != nil {
		return err
	}
	defer s.core.Unsubscribe(sub.Conn)

	s.counters.PollingOpened()
	defer s.counters.PollingClosed()
	s.metrics.ConnectionOpened(TransportPolling)
	defer s.metrics.ConnectionClosed(TransportPolling)

	if len(sub.Backlog) > 0 {
		return s.writeMessages(w, rq, sub.Backlog)
	}

	// Таймаут ожидания не должен отменять контекст чтения курсора.
	waitCtx, cancel := context.WithTimeout(rq.http.Context(), s.pollTimeout)
	defer cancel()

	conn := newConnection(sub.Conn, sub.Seen)
	o, reason := conn.Next(waitCtx)
	switch {
	case o != nil:
		return s.writeLive(w, rq, o)
	case reason.Code() != 0:
		return closedError{reason: reason}
	default:
		return s.writeTimeout(w, rq, conn, cursor)
	}
}

func (s *Server) writeLive(w http.ResponseWriter, rq *request, o *protocol.Outgoing) error {
	id, idErr := protocol.MessageIDFromBytes(o.Message.GetId())
	if rq.binary {
		if frame, err := o.Frame(); err == nil && idErr == nil {
			setLastMessageID(w.Header(), id)
			writeFrame(w, frame)
			return nil
		}
	} else if frame, err := o.Legacy(); err == nil {
		setLastMessageID(w.Header(), id)
		writeTextBytes(w, http.StatusOK, frame)
		return nil
	}
	return s.writeMessages(w, rq, []*pb.OutgoingMessage{o.Message})
}

func (s *Server) writeMessages(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	if rq.binary {
		return s.writeBatch(w, rq, msgs)
	}
	s.writeLegacy(w, rq, msgs)
	return nil
}

// Бинарный ответ сохраняет сообщение с неразбираемым mid; курсор его не учтёт.
func (s *Server) writeBatch(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{outgoingResponse(msgs)}})
	if err != nil {
		return err
	}

	setLastMessageID(w.Header(), lastMessageID(msgs, rq.log))
	writeFrame(w, data)
	return nil
}

func (s *Server) writeLegacy(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) {
	stream, last := legacyStream(msgs, rq.log)
	setLastMessageID(w.Header(), last)
	writeTextBytes(w, http.StatusOK, stream)
}

func legacyStream(msgs []*pb.OutgoingMessage, log *slog.Logger) ([]byte, protocol.MessageID) {
	stream := make([]protocol.LegacyMessage, 0, len(msgs))

	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			log.Error("сообщение с неразбираемым идентификатором пропущено", slog.Any("error", err))
			continue
		}
		stream = append(stream, protocol.LegacyMessage{ID: id, Body: m.GetBody()})
		if id.Compare(last) > 0 {
			last = id
		}
	}
	return protocol.LegacyEncoder{}.EncodeBytes(stream...), last
}

// lastMessageID берёт максимум, чтобы курсор не повторял уже полученное.
func lastMessageID(msgs []*pb.OutgoingMessage, log *slog.Logger) protocol.MessageID {
	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			log.Error("идентификатор сообщения не разобран: в курсор оно не войдёт", slog.Any("error", err))
			continue
		}
		if id.Compare(last) > 0 {
			last = id
		}
	}
	return last
}

func setLastMessageID(h http.Header, id protocol.MessageID) {
	if id.IsZero() {
		h.Set(headerLastMessageID, "")
		return
	}
	h.Set(headerLastMessageID, id.String())
}

// parseCursor ограничивает длину значения в журнале: query задаёт клиент.
func (s *Server) parseCursor(rq *request, raw, transport string) *protocol.MessageID {
	id, err := cursorOf(raw)
	if err != nil {
		cursor := raw
		if len(cursor) > maxLoggedPath {
			cursor = cursor[:maxLoggedPath]
		}
		s.metrics.ClientInputRejected(InputCursor)
		s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "cursor/"+rq.tenant.ID+"/"+transport,
			"курсор докачки не разобран, запрос обслуживается как подписка без курсора",
			slog.String("transport", transport), slog.String("cursor", cursor), slog.Int("length", len(raw)))
		return nil
	}
	return id
}

// cursorOf — курсор докачки из значения query. Исходов три: курсор; nil без
// ошибки — курсора нет; ошибка — значение не прошло грамматику ^[0-9]{26}$.
func cursorOf(raw string) (*protocol.MessageID, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := protocol.ParseMessageID(raw)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func writePreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set(headerAllowMethods, corsAllowMethods)
	h.Set(headerAllowHeaders, corsAllowHeaders)
	writeText(w, http.StatusOK, "")
}
