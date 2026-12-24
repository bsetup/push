package transport

import (
	"context"
	"log/slog"
	"net/http"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// writeTimeout отвечает по истечении defaultPollTimeout: 304 с пустым телом,
// литеральным Expires и курсором для следующего запроса (FR-13).
//
// Без курсора ответ несёт последний mid каналов, и он станет курсором клиента.
// Чтение дожидается конца партии, видимой в нём (Core.LastID, см. settle,
// ADR-0040), и всё, что оно увидело, к его возврату разослано. Сообщение,
// пришедшее за это время в очередь соединения, опрос отдаёт им самим, а не
// курсором за ним: иначе оно ушло бы вместе со снятым соединением, а
// следующий опрос его не докачал бы.
func (s *Server) writeTimeout(w http.ResponseWriter, rq *request, conn *Connection, cursor *protocol.MessageID) error {
	// Каналы — соединения, а не запроса: повторы убраны до всех шагов
	// (ADR-0037), и чтение последнего mid не исключение.
	refs := conn.conn.Refs()
	w.Header().Set(headerExpires, expiresLiteral)
	if cursor != nil {
		// С курсором возвращается переданный mid как есть, и нулевой тоже, 26
		// нулями (polling.js:96-102), а хранилище повторно не опрашивается
		// (site/content/docs/compatibility/routes.md §1.5, п. 2).
		w.Header().Set(headerLastMessageID, cursor.String())
		writeText(w, http.StatusNotModified, "")
		return nil
	}

	var last protocol.MessageID
	switch {
	case shuttingDown(rq.http.Context()):
		// Контекст отменён, но ответ уходит: так выглядит остановка процесса,
		// где отмена приходит через BaseContext слушателя, а 304 доезжает до
		// клиента.
		id := s.lastIDOnShutdown(rq, refs)
		if done, err := s.answerArrived(w, rq, conn); done {
			return err
		}
		last = id
	case rq.http.Context().Err() != nil:
		// Контекст отменён не остановкой, значит, клиент бросил запрос сам:
		// отвечать ему некому, читать курсор незачем.
		rq.log.Debug("клиент ушёл, не дождавшись ответа long-polling")
	default:
		id, err := s.core.LastID(rq.http.Context(), rq.tenant, refs)
		if err != nil {
			if !shuttingDown(rq.http.Context()) {
				return err
			}
			// Остановка пришла посреди чтения: отмена прервала ожидание
			// партии, а ответ клиенту всё равно уходит, и курсор ему нужен
			// тот же, что у опроса, отменённого остановкой до чтения.
			id = s.lastIDOnShutdown(rq, refs)
		}
		if done, err := s.answerArrived(w, rq, conn); done {
			return err
		}
		last = id
	}

	setLastMessageID(w.Header(), last)
	// Content-Type у 304 net/http вычёркивает вместе с Content-Length: тела на
	// этом статусе быть не может. Проверенный на стенде набор заголовков
	// таймаута (site/content/docs/compatibility/evidence.md §11.1) его и не содержит.
	writeText(w, http.StatusNotModified, "")
	return nil
}

// lastIDOnShutdown — курсор ответа опроса на остановке процесса. Курсор нужен
// клиенту тогда: с пустым заголовком он переподключится «с нуля» и пропустит
// всё, что опубликовано до его возвращения. Чтение идёт на контексте без
// отмены с коротким сроком lastIDGrace, потому что отменённый дал бы отказ на
// ровном месте. Неудача чтения в 4011 не превращается: клиента, возможно,
// уже нет, и осмысленнее отдать пустой курсор, чем отказ.
func (s *Server) lastIDOnShutdown(rq *request, refs []channel.Ref) protocol.MessageID {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(rq.http.Context()), lastIDGrace)
	defer cancel()
	id, err := s.core.LastID(ctx, rq.tenant, refs)
	switch {
	case err != nil && id.IsZero():
		rq.log.Warn("последний идентификатор канала не прочитан на остановке", slog.Any("error", err))
	case err != nil:
		// Чтение прошло, а партия, видимая в нём, не уложилась в срок:
		// курсор — прочитанный mid. Пустой начал бы клиента с нуля, и он
		// потерял бы всё до своего возвращения, а прочитанный теряет
		// только неразосланное этой партии (ADR-0039, поправка «курсор ответа
		// по таймауту»).
		rq.log.Warn("курсор ответа на остановке — без ожидания партии публикаций",
			slog.String("cursor", id.String()), slog.Any("error", err))
	}
	return id
}

// answerArrived отвечает по исходу ожидания партии (Connection.arrived):
// сообщением, как на живое сообщение и без заголовка Expires ответа 304, или
// кодом 4029 вытеснения. Первое значение false означает, что отвечать нужно
// курсором.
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
