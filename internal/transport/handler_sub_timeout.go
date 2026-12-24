package transport

import (
	"context"
	"log/slog"
	"net/http"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// После ожидания партии выдаём пришедшее сообщение, чтобы курсор его не пропустил.
func (s *Server) writeTimeout(w http.ResponseWriter, rq *request, conn *Connection, cursor *protocol.MessageID) error {
	refs := conn.conn.Refs()
	w.Header().Set(headerExpires, expiresLiteral)
	if cursor != nil {
		// С курсором возвращается переданный mid как есть, и нулевой тоже, 26
		// нулями; хранилище повторно не опрашивается (polling.js:96-102).
		w.Header().Set(headerLastMessageID, cursor.String())
		writeText(w, http.StatusNotModified, "")
		return nil
	}

	var last protocol.MessageID
	switch {
	case shuttingDown(rq.http.Context()):
		id := s.lastIDOnShutdown(rq, refs)
		if done, err := s.answerArrived(w, rq, conn); done {
			return err
		}
		last = id
	case rq.http.Context().Err() != nil:
		rq.log.Debug("клиент ушёл, не дождавшись ответа long-polling")
	default:
		id, err := s.core.LastID(rq.http.Context(), rq.tenant, refs)
		if err != nil {
			if !shuttingDown(rq.http.Context()) {
				return err
			}
			id = s.lastIDOnShutdown(rq, refs)
		}
		if done, err := s.answerArrived(w, rq, conn); done {
			return err
		}
		last = id
	}

	setLastMessageID(w.Header(), last)
	writeText(w, http.StatusNotModified, "")
	return nil
}

// lastIDOnShutdown читает курсор без отмены: пустой курсор потерял бы докачку.
func (s *Server) lastIDOnShutdown(rq *request, refs []channel.Ref) protocol.MessageID {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(rq.http.Context()), lastIDGrace)
	defer cancel()
	id, err := s.core.LastID(ctx, rq.tenant, refs)
	switch {
	case err != nil && id.IsZero():
		rq.log.Warn("последний идентификатор канала не прочитан на остановке", slog.Any("error", err))
	case err != nil:
		// Прочитанный mid сохраняем даже при таймауте ожидания партии (ADR-0039).
		rq.log.Warn("курсор ответа на остановке — без ожидания партии публикаций",
			slog.String("cursor", id.String()), slog.Any("error", err))
	}
	return id
}

func (s *Server) answerArrived(w http.ResponseWriter, rq *request, conn *Connection) (bool, error) {
	o, reason := conn.arrived()
	switch {
	case o != nil:
		w.Header().Del(headerExpires)
		return true, s.writeLive(w, rq, o)
	case reason.Code() != 0:
		w.Header().Del(headerExpires)
		return true, closedError{reason: reason}
	}
	return false, nil
}
