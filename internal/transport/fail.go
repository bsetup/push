package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Точка отображения ошибок в ответ (NFR-12): обработчики и обвязка возвращают
// или передают ошибку, а не решают, каким кодом на неё отвечать. Вынесено из
// chain.go по сущности — обвязка решает, пускать ли запрос, а здесь решается,
// чем ответить на отказ и как о нём сообщить.

// Записи об отказе по телу запроса — 413 и 408.
const (
	msgBodyTooLarge = "тело запроса больше предела"
	msgBodyTimeout  = "тело запроса не дочитано в отведённый срок"
)

// failRequest — точка отображения отказа обработчика в ответ HTTP (NFR-12):
// обработчики возвращают ошибку, а не решают, каким кодом на неё отвечать.
// Отказы обвязки до обработчика отвечают прикладным кодом сразу (failCode).
func (s *Server) failRequest(w http.ResponseWriter, rq *request, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		// Тело переросло предел уже при чтении: кода 40xx у этого отказа нет —
		// он транспортный (FR-20). У WebSocket аналога нет: там предел кадра
		// стережёт сама библиотека и закрывает соединение кодом 1009.
		// Соединение закрывается явно, как у отказа по Content-Length
		// (checkPayload): net/http Go 1.27 при переполнении MaxBytesReader
		// дописывает Connection: close уже после Content-Length, и байты
		// ответа расходились бы с отказом по объявленной длине (СК-605).
		s.bodyRefused(rq, InputBodyTooLarge, msgBodyTooLarge, slog.Int64("limit", tooLarge.Limit))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestEntityTooLarge, "")
	case errors.Is(err, errBodyTimeout):
		// Тело не дочитано в срок (П3-07): отказ транспортный, как и 413, —
		// кода 40xx у него нет. Соединение закрывается: недочитанный хвост
		// сбил бы разбор следующего запроса на том же keep-alive.
		s.bodyRefused(rq, InputBodyTimeout, msgBodyTimeout, slog.Any("error", err))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestTimeout, "")
	default:
		writeCode(w, failCode(rq.log, err))
	}
}

// bodyRefused сообщает об отказе по телу запроса — 413 или 408: метрика —
// каждый отказ, журнал — запись warn одна на окно по причине и арендатору.
// Отказ по объявленной длине клиенту ничего не стоит — заголовок
// Content-Length и закрытое соединение, — и строка на запрос выбирала бы предел
// journald на маршруте, открытом наружу (СК-222, NFR-14). Диагностический
// запрос отказ по размеру в журнал не пишет вовсе (FR-53): у оригинала обе
// ветки 413 — один processBody с одной проверкой testKey (routing.js:302-318).
func (s *Server) bodyRefused(rq *request, reason, msg string, attrs ...slog.Attr) {
	s.metrics.ClientInputRejected(reason)
	if reason == InputBodyTooLarge && diagnostic(rq) {
		return
	}
	tenantID := ""
	if rq.tenant != nil {
		tenantID = rq.tenant.ID
	}
	attrs = append(attrs, slog.String("route", rq.route), slog.String("client", clientText(rq.client)))
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, reason+"/"+tenantID, msg, attrs...)
}

// failCode — единственная точка отображения ошибки в прикладной код (NFR-12):
// и статус HTTP, и код кадра закрытия WebSocket берутся отсюда, а не собираются
// на каждом маршруте заново.
func failCode(log *slog.Logger, err error) protocol.Code {
	if code, ok := protocol.CodeOf(err); ok {
		log.Debug("запрос отклонён", slog.Int("code", int(code)), slog.Any("error", err))
		return code
	}
	// Кода нет — значит это отказ сервера, а не запроса. Молчать о нём нельзя
	// (NFR-13), а придумывать тело сверх таблицы контракта — тем более: 500
	// уходит с пустым телом по тому же правилу, по которому его отдаёт
	// getStatusText оригинала при неизвестной причине (FR-25). В кадре закрытия
	// тот же код становится 1000: значения ниже 1000 там недопустимы (FR-18).
	if errors.Is(err, push.ErrNotExecuted) {
		// Отказ исполнения публикации ядро уже записало — одной записью на
		// окно по арендатору (П6-12); смешанный батч /rest/ и кадра WebSocket
		// повторяет его здесь только на debug, как и путь подтверждения
		// приёма (publishFailed, Ф-П1).
		log.Debug("запрос не обслужен", slog.Any("error", err))
		return protocol.Code(http.StatusInternalServerError)
	}
	log.Error("запрос не обслужен", slog.Any("error", err))
	return protocol.Code(http.StatusInternalServerError)
}
