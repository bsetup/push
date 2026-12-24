package transport

import (
	"context"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// handleSubscribe — маршрут подписки: long-polling на paths.sub и paths.subws
// (site/content/docs/compatibility/routes.md §1.5). Маршрут недоверенный, поэтому подпись
// приватного канала обязательна (§3.5).
//
// Роутер сопоставляет с маршрутом только GET и OPTIONS
// (site/content/docs/compatibility/routes.md §1.1), OPTIONS отвечает обвязка, и здесь остаётся
// только long-polling.
func (s *Server) handleSubscribe(w http.ResponseWriter, rq *request) error {
	// Access-Control-Expose-Headers ставит обвязка маршрута (specSub).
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

	// Опрос — живое соединение всё время, пока запрос не ответил: считается он
	// с регистрации в реестре и до снятия с учёта, как incrementConnection
	// оригинала (adapter.js:29,101).
	s.counters.PollingOpened()
	defer s.counters.PollingClosed()
	s.metrics.ConnectionOpened(TransportPolling)
	defer s.metrics.ConnectionClosed(TransportPolling)

	if len(sub.Backlog) > 0 {
		// Накопленное по курсору отдаётся немедленно и соединение закрывается;
		// само сообщение курсора в выборку не входит (FR-14).
		return s.writeMessages(w, rq, sub.Backlog)
	}

	// Ожидание живёт на производном контексте: истекать должен таймаут
	// long-polling, а контекст запроса нужен живым, потому что по нему в ветке
	// таймаута читается последний идентификатор канала.
	waitCtx, cancel := context.WithTimeout(rq.http.Context(), s.pollTimeout)
	defer cancel()

	conn := newConnection(sub.Conn, sub.Seen)
	o, reason := conn.Next(waitCtx)
	switch {
	case o != nil:
		// Одно сообщение — один ответ: это HTTP-long-poll, а не потоковый
		// ответ (site/content/docs/compatibility/routes.md §1.5, п. 3).
		return s.writeLive(w, rq, o)
	case reason.Code() != 0:
		return closedError{reason: reason}
	default:
		return s.writeTimeout(w, rq, conn, cursor)
	}
}

// writeLive отдаёт живое сообщение его кадром, закодированным один раз на
// сообщение и общим для всех получателей. Если кадра нет (сообщение с
// неразбираемым mid), ответ собирается обычным путём, который об этом пишет.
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

// writeMessages отдаёт сообщения в том формате, который выбран при подписке:
// кадр ResponseBatch в binaryMode и легаси-текстовый поток иначе (FR-21, FR-22).
func (s *Server) writeMessages(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	if rq.binary {
		return s.writeBatch(w, rq, msgs)
	}
	s.writeLegacy(w, rq, msgs)
	return nil
}

// writeBatch — бинарный ответ подписки: все сообщения одним Response внутри
// одного ResponseBatch (site/content/docs/compatibility/formats.md §7.2, вектор стенда —
// site/content/docs/compatibility/evidence.md §11.1).
// Сообщение с неразбираемым идентификатором отсюда не выпадает, в отличие от
// текстовой ветки: на проводе идентификатор — это байты как есть, разбирать их
// незачем; в курсор такое сообщение всё равно не войдёт.
func (s *Server) writeBatch(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{outgoingResponse(msgs)}})
	if err != nil {
		// Кодирование отказало: писать в ответ ещё нечего, ошибку целиком
		// отображает failRequest, и там её запишут в журнал (NFR-12, NFR-13).
		return err
	}

	setLastMessageID(w.Header(), lastMessageID(msgs, rq.log))
	writeFrame(w, data)
	return nil
}

// writeLegacy отдаёт сообщения легаси-текстовым потоком: маркеры без
// разделителя между кадрами, тело подставляется сырым, кроме замен, без которых
// кадр резала бы регулярка клиента (FR-22, FR-23, ADR-0062).
func (s *Server) writeLegacy(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) {
	stream, last := legacyStream(msgs, rq.log)
	setLastMessageID(w.Header(), last)
	writeTextBytes(w, http.StatusOK, stream)
}

// legacyStream собирает легаси-текстовый поток и наибольший разобранный
// идентификатор — курсор следующего запроса. Общий для обоих транспортов:
// WebSocket отдаёт тем же потоком, только кадром, а не телом ответа.
func legacyStream(msgs []*pb.OutgoingMessage, log *slog.Logger) ([]byte, protocol.MessageID) {
	stream := make([]protocol.LegacyMessage, 0, len(msgs))

	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			// Кадр без mid не собрать, поле входит в шаблон, поэтому в
			// текстовом режиме сообщение теряется. Молчать об этом нельзя
			// (NFR-13).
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

// lastMessageID — курсор следующего запроса: наибольший разобранный
// идентификатор ответа, а не последний по порядку (site/content/docs/compatibility/requests.md
// §2.3). Докачка и так идёт по возрастанию mid (§1.5, п. 2), а живое
// сообщение отдаётся по одному; максимум держит курсор верхней границей
// отданного при любом порядке вызывающего, иначе следующий запрос докачал бы
// уже полученное. Текстовая ветка считает курсор тем же правилом в
// legacyStream.
func lastMessageID(msgs []*pb.OutgoingMessage, log *slog.Logger) protocol.MessageID {
	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			// Сообщение уйдёт клиенту, но курсор его не учтёт, и на следующем
			// запросе оно придёт повторно: молчать об этом нельзя (NFR-13).
			log.Error("идентификатор сообщения не разобран: в курсор оно не войдёт", slog.Any("error", err))
			continue
		}
		if id.Compare(last) > 0 {
			last = id
		}
	}
	return last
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

// parseCursor разбирает курсор докачки; nil — курсора нет. Значение, не
// прошедшее грамматику ^[0-9]{26}$, считается отсутствием курсора, а не
// ошибкой запроса: оригинал кладёт в поле null и обслуживает запрос как
// обычный long-poll «нового клиента», отдельного кода 4xxx для этого случая
// нет (site/content/docs/compatibility/requests.md §2.1). 26 нулей грамматику проходят и курсором
// остаются.
//
// Запись о неразобранном курсоре одна на окно по арендатору и транспорту,
// метрика считает каждый. Значение идёт в неё обрезанным по тому же правилу,
// что путь в отказах роутера: курсор — часть query любой длины до предела
// заголовков, и ошибка разбора, цитирующая его целиком через %q, дала бы
// запись в мегабайты.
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

// writePreflight — ответ CORS-preflight маршрута подписки (FR-19,
// site/content/docs/compatibility/requests.md §2.3). Набор заголовков снят со стенда
// (site/content/docs/compatibility/evidence.md §11.1). Access-Control-Expose-Headers в него
// не входит: он стоит на ответах long-polling.
func writePreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set(headerAllowMethods, corsAllowMethods)
	h.Set(headerAllowHeaders, corsAllowHeaders)
	writeText(w, http.StatusOK, "")
}
