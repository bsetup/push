package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Записи об отказе по телу запроса — 413 и 408.
const (
	msgBodyTooLarge = "тело запроса больше предела"
	msgBodyTimeout  = "тело запроса не дочитано в отведённый срок"
	msgBodyGone     = "клиент ушёл, не дочитав тело"
)

// failRequest отвечает на ошибку, которую вернул обработчик (NFR-12, см.
// failCode). Отказы обвязки до обработчика отвечают прикладным кодом сразу,
// минуя failRequest.
func (s *Server) failRequest(w http.ResponseWriter, rq *request, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		// Тело переросло предел при чтении: отказ транспортный, кода 40xx у
		// него нет (FR-20). У WebSocket аналога нет: там предел кадра стережёт
		// библиотека и закрывает соединение кодом 1009.
		// Соединение закрывается явно, как у отказа по Content-Length
		// (checkPayload): net/http Go 1.27 при переполнении MaxBytesReader
		// дописывает Connection: close уже после Content-Length, и байты
		// ответа расходились бы с отказом по объявленной длине.
		s.bodyRefused(rq, InputBodyTooLarge, msgBodyTooLarge, slog.Int64("limit", tooLarge.Limit))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestEntityTooLarge, "")
	case errors.Is(err, errBodyTimeout):
		// Тело не дочитано в срок: отказ транспортный, как 413, кода 40xx у
		// него нет. Соединение закрывается: недочитанный хвост сбил бы разбор
		// следующего запроса на том же keep-alive.
		s.bodyRefused(rq, InputBodyTimeout, msgBodyTimeout, slog.Any("error", err))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestTimeout, "")
	case errors.Is(err, errBodyGone):
		// Тело оборвал ушедший клиент: это не отказ сервера, и отказом он не
		// считается (docs/go-skills.md), как уход клиента в WebSocket
		// (peerGone, ws_frame.go). Метрики нет: уход клиента — не деградация.
		// Ответ прежний — 500 с пустым телом, провод не меняется.
		rq.log.Debug(msgBodyGone, slog.Any("error", err))
		writeCode(w, protocol.Code(http.StatusInternalServerError))
	default:
		writeCode(w, failCode(rq.log, err))
	}
}

// bodyRefused сообщает об отказе по телу запроса, 413 или 408: метрика
// считает каждый отказ, журнал получает одну запись warn на окно по причине и
// арендатору. Отказ по объявленной длине клиенту ничего не стоит (заголовок
// Content-Length и закрытое соединение), и строка на запрос выбирала бы предел
// journald на маршруте, открытом наружу (NFR-13). Диагностический запрос
// отказ по размеру в журнал не пишет (FR-53): у оригинала обе ветки 413 —
// один processBody с одной проверкой testKey (routing.js:302-318).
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

// failCode — единственная точка, где отказ обработчика или обвязки
// становится прикладным кодом (NFR-12): обработчики возвращают ошибку и код не
// выбирают, и статус HTTP, и код кадра закрытия WebSocket берутся отсюда.
func failCode(log *slog.Logger, err error) protocol.Code {
	if code, ok := protocol.CodeOf(err); ok {
		log.Debug("запрос отклонён", slog.Int("code", int(code)), slog.Any("error", err))
		return code
	}
	// Кода нет, значит отказ внутренний. Молчать о нём нельзя (NFR-13), а
	// придумывать тело сверх таблицы контракта тем более: 500 уходит с пустым
	// телом по тому же правилу, по которому его отдаёт getStatusText оригинала
	// при неизвестной причине (FR-25). В кадре закрытия тот же код становится
	// 1000: значения ниже 1000 там недопустимы (FR-18).
	if errors.Is(err, push.ErrNotExecuted) {
		// Отказ исполнения публикации ядро уже записало одной записью на окно
		// по арендатору; смешанный батч /rest/ и кадра WebSocket повторяет его
		// здесь только на debug, как и путь подтверждения приёма
		// (publishFailed).
		log.Debug("запрос не обслужен", slog.Any("error", err))
		return protocol.Code(http.StatusInternalServerError)
	}
	log.Error("запрос не обслужен", slog.Any("error", err))
	return protocol.Code(http.StatusInternalServerError)
}
