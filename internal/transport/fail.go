package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

const (
	msgBodyTooLarge = "тело запроса больше предела"
	msgBodyTimeout  = "тело запроса не дочитано в отведённый срок"
	msgBodyGone     = "клиент ушёл, не дочитав тело"
)

func (s *Server) failRequest(w http.ResponseWriter, rq *request, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		// Явный Connection: close сохраняет порядок заголовков как при отказе по Content-Length.
		s.bodyRefused(rq, InputBodyTooLarge, msgBodyTooLarge, slog.Int64("limit", tooLarge.Limit))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestEntityTooLarge, "")
	case errors.Is(err, errBodyTimeout):
		s.bodyRefused(rq, InputBodyTimeout, msgBodyTimeout, slog.Any("error", err))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestTimeout, "")
	case errors.Is(err, errBodyGone):
		rq.log.Debug(msgBodyGone, slog.Any("error", err))
		writeCode(w, protocol.Code(http.StatusInternalServerError))
	default:
		writeCode(w, failCode(rq.log, err))
	}
}

// bodyRefused прореживает записи: дешёвые отказы по Content-Length могут заполнить журнал.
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

func failCode(log *slog.Logger, err error) protocol.Code {
	if code, ok := protocol.CodeOf(err); ok {
		log.Debug("запрос отклонён", slog.Int("code", int(code)), slog.Any("error", err))
		return code
	}
	if errors.Is(err, push.ErrNotExecuted) {
		// Отказ исполнения публикации ядро уже записало одной записью на окно
		// по арендатору; здесь остаётся debug с request_id.
		log.Debug("запрос не обслужен", slog.Any("error", err))
		return protocol.Code(http.StatusInternalServerError)
	}
	log.Error("запрос не обслужен", slog.Any("error", err))
	return protocol.Code(http.StatusInternalServerError)
}
