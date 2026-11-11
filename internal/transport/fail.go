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
// чем ответить на отказ.

// failRequest — fail для отказа обработчика. Тело без объявленной длины
// отсекается при чтении, и у диагностического запроса этот 413 уходит без
// записи в журнал (FR-53) так же, как отказ по объявленной длине в
// checkPayload: у оригинала обе ветки — один processBody с одной проверкой
// testKey (routing.js:302-318).
func (s *Server) failRequest(w http.ResponseWriter, rq *request, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) && diagnostic(rq) {
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return
	}
	s.fail(w, rq.log, err)
}

// fail — точка отображения ошибки в ответ HTTP (NFR-12): обработчики
// возвращают ошибку, а не решают, каким кодом на неё отвечать.
func (s *Server) fail(w http.ResponseWriter, log *slog.Logger, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		// Тело переросло предел уже при чтении: кода 40xx у этого отказа нет —
		// он транспортный (FR-20). У WebSocket аналога нет: там предел кадра
		// стережёт сама библиотека и закрывает соединение кодом 1009.
		log.Warn("тело запроса больше предела", slog.Int64("limit", tooLarge.Limit))
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return
	}
	if errors.Is(err, errBodyTimeout) {
		// Тело не дочитано в срок (П3-07): отказ транспортный, как и 413, —
		// кода 40xx у него нет. Соединение закрывается: недочитанный хвост
		// сбил бы разбор следующего запроса на том же keep-alive.
		log.Warn("тело запроса не дочитано в отведённый срок", slog.Any("error", err))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestTimeout, "")
		return
	}
	writeCode(w, failCode(log, err))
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
