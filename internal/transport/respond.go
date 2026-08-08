package transport

import (
	"net/http"

	"bsetup-push/internal/protocol"
)

// Заголовки ответа и их значения — дословно docs/compatibility.md §2.3.
// Ни одно значение не собирается программно и не переводится: это байты
// внешнего контракта, а не текст сервера.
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
	// contentTypeText — тип всех текстовых ответов. Без charset: у оригинала
	// его нет, а http.Error дописал бы «; charset=utf-8» и изменил байты.
	contentTypeText = "text/plain"

	// allowOriginAny стоит на каждом ответе, включая 404 и 413.
	allowOriginAny = "*"

	// Ответ CORS-preflight маршрута подписки (FR-19).
	corsAllowMethods = "POST, GET, DELETE, OPTIONS"
	corsAllowHeaders = "If-Modified-Since, If-None-Match"

	// expiresLiteral — литерал оригинала, а не вычисляемая дата: значение
	// уходит клиенту на каждом таймауте long-polling как есть (FR-13).
	expiresLiteral = "Thu, 01 Jan 1973 11:11:01 GMT"
)

// writeText отдаёт текстовый ответ. Заголовки ставятся до WriteHeader: после
// него запись в http.Header уже ни на что не влияет.
func writeText(w http.ResponseWriter, status int, body string) {
	h := w.Header()
	h.Set(headerContentType, contentTypeText)
	h.Set(headerAllowOrigin, allowOriginAny)
	w.WriteHeader(status)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

// writeCode отдаёт прикладной отказ: тело «<код>: <текст>» в text/plain даже на
// маршрутах с protobuf-ответом, статус — по таблице кода (FR-25).
func writeCode(w http.ResponseWriter, code protocol.Code) {
	writeText(w, code.HTTPStatus(), code.StatusText())
}
