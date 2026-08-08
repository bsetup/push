package transport

import (
	"context"
	"log/slog"
	"net/http"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// handleSubscribe — маршрут подписки: long-polling на paths.sub и paths.subws
// (docs/compatibility.md §1.5). Маршрут недоверенный, поэтому подпись
// приватного канала обязательна (§3.5).
//
// Метод сюда доходит только допустимый — GET или OPTIONS: остальные роутер не
// сопоставляет вовсе (docs/compatibility.md §1.1). OPTIONS перехватывает
// обвязка, поэтому здесь остаётся только long-polling.
func (s *Server) handleSubscribe(w http.ResponseWriter, rq *request) error {
	// Заголовок ставится до любой ветки: он принадлежит всем ответам маршрута
	// подписки, включая отказы (docs/compatibility.md §2.3), а отказ уезжает в
	// общую точку выхода и о маршруте уже не знает.
	w.Header().Set(headerExposeHeaders, headerLastMessageID)

	query := rq.http.URL.Query()

	refs, err := rq.tenant.Verifier().ParseChannelID(query.Get(paramChannelID), true)
	if err != nil {
		return err
	}
	if query.Get(paramBinaryMode) == "true" {
		// Бинарный ответ подписки приходит вместе с protobuf-кодеком маршрутов
		// в шаге 8; до тех пор ответ уходит легаси-текстом. Молча подменять
		// формат нельзя — запись в лог единственное, чем этот шов виден
		// (docs/plans/01-current.md).
		rq.log.Warn("binaryMode на маршруте подписки ещё не реализован, ответ уходит легаси-текстом")
	}

	cursor := parseCursor(query.Get(paramMessageID), rq.log)

	sub, err := s.core.Subscribe(rq.http.Context(), push.SubscribeRequest{
		Tenant: rq.tenant, Refs: refs, Cursor: cursor,
	})
	if err != nil {
		return err
	}
	defer s.core.Unsubscribe(sub.Conn)

	if len(sub.Backlog) > 0 {
		// Накопленное по курсору отдаётся немедленно и соединение закрывается;
		// само сообщение курсора в выборку не входит (FR-14).
		s.writeMessages(w, rq, sub.Backlog)
		return nil
	}

	// Ожидание живёт на производном контексте: истечь обязан именно таймаут
	// long-polling, а контекст запроса нужен живым — по нему в ветке таймаута
	// читается последний идентификатор канала.
	waitCtx, cancel := context.WithTimeout(rq.http.Context(), s.pollTimeout)
	defer cancel()

	msg, reason := newConnection(sub.Conn).Next(waitCtx)
	switch {
	case msg != nil:
		// Одно сообщение — один ответ: это HTTP-long-poll, а не потоковый
		// ответ (docs/compatibility.md §1.5 п.3).
		s.writeMessages(w, rq, []*pb.OutgoingMessage{msg})
		return nil
	case reason.Code() != 0:
		return closedError{reason: reason}
	default:
		return s.writeTimeout(w, rq, refs, cursor)
	}
}

// writeTimeout отвечает по истечении сорока секунд ожидания: 304 с пустым
// телом, литеральным Expires и курсором для следующего запроса (FR-13).
func (s *Server) writeTimeout(w http.ResponseWriter, rq *request, refs []channel.Ref, cursor protocol.MessageID) error {
	last := cursor
	switch {
	case !cursor.IsZero():
		// С курсором возвращается переданный mid, и хранилище не опрашивается
		// повторно (docs/compatibility.md §1.5 п.2).
	case rq.http.Context().Err() != nil:
		// Контекст мёртв — но ответ всё равно уходит: так выглядит остановка
		// процесса, где отмена приходит через BaseContext слушателя, а 304
		// доезжает до клиента. Курсор ему нужен именно тогда: с пустым
		// заголовком клиент переподключится «с нуля» и пропустит всё, что
		// опубликовано до его возвращения. Чтение идёт на отвязанном контексте
		// с коротким сроком — отменённый дал бы отказ на ровном месте, — а
		// неудача этого чтения не превращается в 4011: клиента, возможно, уже
		// нет, и осмысленнее отдать пустой курсор, чем отказ.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(rq.http.Context()), lastIDGrace)
		defer cancel()
		id, err := s.core.LastID(ctx, rq.tenant, refs)
		if err != nil {
			rq.log.Warn("последний идентификатор канала не прочитан на остановке", slog.Any("error", err))
			break
		}
		last = id
	default:
		id, err := s.core.LastID(rq.http.Context(), rq.tenant, refs)
		if err != nil {
			return err
		}
		last = id
	}

	w.Header().Set(headerExpires, expiresLiteral)
	setLastMessageID(w.Header(), last)
	// Content-Type у 304 net/http вычёркивает вместе с Content-Length: тела на
	// этом статусе быть не может. Проверенный на стенде набор заголовков
	// таймаута (docs/compatibility.md §11.1) его и не содержит.
	writeText(w, http.StatusNotModified, "")
	return nil
}

// writeMessages отдаёт сообщения легаси-текстовым потоком: маркеры без
// разделителя между кадрами, тело подставляется сырым (FR-22, FR-23).
func (s *Server) writeMessages(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) {
	enc := protocol.LegacyEncoder{Log: rq.log}
	stream := make([]protocol.LegacyMessage, 0, len(msgs))

	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			// Сообщение без разбираемого mid клиенту бесполезно: именно им он
			// продолжает докачку. Молчать об этом нельзя (NFR-13).
			rq.log.Error("сообщение с неразбираемым идентификатором пропущено", slog.Any("error", err))
			continue
		}
		stream = append(stream, protocol.LegacyMessage{ID: id, Body: m.GetBody()})
		// Наибольший, а не последний по порядку: mid выдаётся до рассылки, и
		// порядок буфера соединения может разойтись с порядком идентификаторов.
		// Курсор обязан быть верхней границей отданного, иначе следующий запрос
		// докачает уже полученное.
		if id.Compare(last) > 0 {
			last = id
		}
	}

	setLastMessageID(w.Header(), last)
	writeText(w, http.StatusOK, enc.Encode(stream...))
}

// setLastMessageID ставит курсор следующего запроса. Нулевой идентификатор
// уходит пустой строкой — у канала без истории курсора нет.
func setLastMessageID(h http.Header, id protocol.MessageID) {
	if id.IsZero() {
		h.Set(headerLastMessageID, "")
		return
	}
	h.Set(headerLastMessageID, id.String())
}

// parseCursor разбирает курсор докачки. Значение, не прошедшее грамматику
// ^[0-9]{26}$, — это отсутствие курсора, а не ошибка запроса: оригинал кладёт в
// поле null и обслуживает запрос как обычный long-poll «нового клиента»,
// отдельного кода 4xxx для этого случая нет (docs/compatibility.md §2.1).
func parseCursor(raw string, log *slog.Logger) protocol.MessageID {
	if raw == "" {
		return protocol.MessageID{}
	}
	id, err := protocol.ParseMessageID(raw)
	if err != nil {
		log.Warn("курсор докачки не разобран, запрос обслуживается как подписка без курсора",
			slog.Any("error", err))
		return protocol.MessageID{}
	}
	return id
}

// writePreflight — ответ CORS-preflight маршрута подписки (FR-19,
// docs/compatibility.md §2.3). Набор заголовков фиксирован и снят со стенда
// (§11.1); Access-Control-Expose-Headers в него не входит — он принадлежит
// ответам long-polling, а не preflight.
func writePreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set(headerAllowMethods, corsAllowMethods)
	h.Set(headerAllowHeaders, corsAllowHeaders)
	writeText(w, http.StatusOK, "")
}
