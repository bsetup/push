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

	query := searchParams(rq.http)

	refs, err := rq.tenant.Verifier().ParseChannelID(query.Get(paramChannelID), true)
	if err != nil {
		return err
	}

	cursor := s.parseCursor(rq, query.Get(paramMessageID), TransportPolling)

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

	// Ожидание живёт на производном контексте: истечь обязан именно таймаут
	// long-polling, а контекст запроса нужен живым — по нему в ветке таймаута
	// читается последний идентификатор канала.
	waitCtx, cancel := context.WithTimeout(rq.http.Context(), s.pollTimeout)
	defer cancel()

	o, reason := newConnection(sub.Conn, sub.Seen).Next(waitCtx)
	switch {
	case o != nil:
		// Одно сообщение — один ответ: это HTTP-long-poll, а не потоковый
		// ответ (docs/compatibility.md §1.5 п.3).
		return s.writeLive(w, rq, o)
	case reason.Code() != 0:
		return closedError{reason: reason}
	default:
		// Каналы — соединения, а не запроса: повторы убраны до всех шагов
		// (ADR-0037), и чтение последнего mid не исключение.
		return s.writeTimeout(w, rq, sub.Conn.Refs(), cursor)
	}
}

// writeTimeout отвечает по истечении сорока секунд ожидания: 304 с пустым
// телом, литеральным Expires и курсором для следующего запроса (FR-13).
func (s *Server) writeTimeout(w http.ResponseWriter, rq *request, refs []channel.Ref, cursor *protocol.MessageID) error {
	w.Header().Set(headerExpires, expiresLiteral)
	if cursor != nil {
		// С курсором возвращается переданный mid — и нулевой тоже, как есть,
		// двадцатью шестью нулями (polling.js:96-102), — и хранилище не
		// опрашивается повторно (docs/compatibility.md §1.5 п.2).
		w.Header().Set(headerLastMessageID, cursor.String())
		writeText(w, http.StatusNotModified, "")
		return nil
	}

	var last protocol.MessageID
	switch {
	case shuttingDown(rq.http.Context()):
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
	case rq.http.Context().Err() != nil:
		// Контекст отменён не остановкой — значит, клиент бросил запрос сам.
		// Отвечать ему некому, и курсор читать незачем (V1, П4-15).
		rq.log.Debug("клиент ушёл, не дождавшись ответа long-polling")
	default:
		id, err := s.core.LastID(rq.http.Context(), rq.tenant, refs)
		if err != nil {
			return err
		}
		last = id
	}

	setLastMessageID(w.Header(), last)
	// Content-Type у 304 net/http вычёркивает вместе с Content-Length: тела на
	// этом статусе быть не может. Проверенный на стенде набор заголовков
	// таймаута (docs/compatibility.md §11.1) его и не содержит.
	writeText(w, http.StatusNotModified, "")
	return nil
}

// writeLive отдаёт живое сообщение его кадром, закодированным один раз на
// сообщение и общим для всех получателей (П7-02). Кадра нет — сообщение с
// неразбираемым mid — ответ собирается обычным путём, который об этом пишет.
func (s *Server) writeLive(w http.ResponseWriter, rq *request, o *protocol.Outgoing) error {
	id, idErr := protocol.MessageIDFromBytes(o.Message.GetId())
	if binaryMode(rq.http) {
		if frame, err := o.Frame(); err == nil && idErr == nil {
			setLastMessageID(w.Header(), id)
			writeFrame(w, frame)
			return nil
		}
	} else if frame, err := o.Legacy(); err == nil {
		setLastMessageID(w.Header(), id)
		writeText(w, http.StatusOK, string(frame))
		return nil
	}
	return s.writeMessages(w, rq, []*pb.OutgoingMessage{o.Message})
}

// writeMessages отдаёт сообщения в том формате, который выбран при подписке:
// кадр ResponseBatch в binaryMode и легаси-текстовый поток иначе (FR-21, FR-22).
func (s *Server) writeMessages(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	if binaryMode(rq.http) {
		return s.writeBatch(w, rq, msgs)
	}
	s.writeLegacy(w, rq, msgs)
	return nil
}

// writeBatch — бинарный ответ подписки: все сообщения одним Response внутри
// одного ResponseBatch (docs/compatibility.md §7.2, вектор стенда §11.1).
// Сообщение с неразбираемым идентификатором отсюда не выпадает, в отличие от
// текстовой ветки: на проводе идентификатор — это байты как есть, разбирать их
// незачем; в курсор такое сообщение всё равно не войдёт.
func (s *Server) writeBatch(w http.ResponseWriter, rq *request, msgs []*pb.OutgoingMessage) error {
	data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{outgoingResponse(msgs)}})
	if err != nil {
		// Кодирование отказало — писать в ответ ещё нечего, и отказ уезжает в
		// общую точку отображения целым (NFR-12, NFR-13).
		return err
	}

	setLastMessageID(w.Header(), lastMessageID(msgs, rq.log))
	writeFrame(w, data)
	return nil
}

// writeLegacy отдаёт сообщения легаси-текстовым потоком: маркеры без
// разделителя между кадрами, тело подставляется сырым (FR-22, FR-23).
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
			// Кадр без mid не собрать — поле входит в шаблон, — поэтому в
			// текстовом режиме сообщение теряется. Молчать нельзя (NFR-13).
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
// идентификатор ответа, а не последний по порядку. mid выдаётся до рассылки, и
// порядок буфера соединения может разойтись с порядком идентификаторов; курсор
// обязан быть верхней границей отданного, иначе следующий запрос докачает уже
// полученное.
func lastMessageID(msgs []*pb.OutgoingMessage, log *slog.Logger) protocol.MessageID {
	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			// Сообщение уйдёт клиенту, но курсор его не учтёт — значит на
			// следующем запросе оно придёт повторно (NFR-13).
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
// прошедшее грамматику ^[0-9]{26}$, — это отсутствие курсора, а не ошибка
// запроса: оригинал кладёт в поле null и обслуживает запрос как обычный
// long-poll «нового клиента», отдельного кода 4xxx для этого случая нет
// (docs/compatibility.md §2.1). Двадцать шесть нулей грамматику проходят и
// курсором остаются (аудит П2-07).
//
// Запись о неразобранном курсоре — одна на окно по арендатору и транспорту,
// метрика — каждый (Ф-В3); значение в неё идёт обрезанным по тому же правилу,
// что путь в отказах роутера: курсор — часть query любой длины до предела
// заголовков, и ошибка разбора, цитирующая его целиком через %q, давала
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

// cursorOf — курсор докачки из значения query: nil без ошибки — курсора нет,
// ошибка — значение не прошло грамматику ^[0-9]{26}$.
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
// docs/compatibility.md §2.3). Набор заголовков фиксирован и снят со стенда
// (§11.1); Access-Control-Expose-Headers в него не входит — он принадлежит
// ответам long-polling, а не preflight.
func writePreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set(headerAllowMethods, corsAllowMethods)
	h.Set(headerAllowHeaders, corsAllowHeaders)
	writeText(w, http.StatusOK, "")
}
