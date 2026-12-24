package transport

import (
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

const (
	headerContentType   = "Content-Type"
	headerAllowOrigin   = "Access-Control-Allow-Origin"
	headerExposeHeaders = "Access-Control-Expose-Headers"
	headerAllowMethods  = "Access-Control-Allow-Methods"
	headerAllowHeaders  = "Access-Control-Allow-Headers"
	headerExpires       = "Expires"
	headerLastMessageID = "Last-Message-Id"
	headerConnection    = "Connection"
	headerContentLength = "Content-Length"
)

const (
	// Оригинал отправляет text/plain без charset.
	contentTypeText = "text/plain"

	contentTypeBinary = "application/octet-stream"

	allowOriginAny = "*"

	corsAllowMethods = "POST, GET, DELETE, OPTIONS"
	corsAllowHeaders = "If-Modified-Since, If-None-Match"

	expiresLiteral = "Thu, 01 Jan 1973 11:11:01 GMT"
)

func writeText(w http.ResponseWriter, status int, body string) {
	writeTextBytes(w, status, []byte(body))
}

func writeTextBytes(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set(headerContentType, contentTypeText)
	h.Set(headerAllowOrigin, allowOriginAny)
	w.WriteHeader(status)
	if len(body) > 0 {
		// Отказ записи означает ушедшего клиента: ответ уже отправлен.
		// G705: кадры pull.js передаются как text/plain; экранирование сломало бы контракт.
		_, _ = w.Write(body) //nolint:gosec // G705: тело — кадры протокола text/plain для pull.js, см. выше
	}
}

// ackReceipt задаёт Content-Length: 0, чтобы не ждать окончания chunked-ответа.
// Flush отправляет ACK до завершения обработки (ADR-0004).
func ackReceipt(w http.ResponseWriter, log *slog.Logger) {
	w.Header().Set(headerContentLength, "0")
	writeText(w, http.StatusOK, "")
	if err := http.NewResponseController(w).Flush(); err != nil {
		log.Warn("ответ о приёме не удалось отправить немедленно", slog.Any("error", err))
	}
}

func writeFrame(w http.ResponseWriter, body []byte) {
	h := w.Header()
	h.Set(headerContentType, contentTypeBinary)
	h.Set(headerAllowOrigin, allowOriginAny)
	w.WriteHeader(http.StatusOK)
	if len(body) > 0 {
		// Отказ записи — ушедший клиент, как у writeTextBytes.
		_, _ = w.Write(body)
	}
}

func writeCode(w http.ResponseWriter, code protocol.Code) {
	writeText(w, code.HTTPStatus(), code.StatusText())
}

func writeResponse(w http.ResponseWriter, rq *request, resp *pb.Response) error {
	if rq.binary {
		data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{resp}})
		if err != nil {
			return err
		}
		writeFrame(w, data)
		return nil
	}

	text, err := textOf(resp)
	if err != nil {
		return err
	}
	writeText(w, http.StatusOK, text)
	return nil
}

func textOf(resp *pb.Response) (string, error) {
	if body, ok := resp.GetCommand().(*pb.Response_ChannelStats); ok {
		return protocol.EncodeChannelInfos(body.ChannelStats.GetChannels()), nil
	}
	return "", fmt.Errorf("ответ команды %T не имеет текстовой формы", resp.GetCommand())
}
