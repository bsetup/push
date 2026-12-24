package transport

import (
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Заголовки ответа и их значения — дословно site/content/docs/compatibility/requests.md §2.3.
// Ни одно значение не собирается программно и не переводится: это байты
// внешнего контракта.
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

	// contentTypeBinary — тип тела в binaryMode: ровно один кадр protobuf без
	// length-префикса (FR-21, site/content/docs/compatibility/requests.md §2.3).
	contentTypeBinary = "application/octet-stream"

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
	writeTextBytes(w, status, []byte(body))
}

// writeTextBytes — writeText для тела, которое уже собрано срезом байт:
// поток легаси-ответа отдаётся без копии в string и обратно.
func writeTextBytes(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set(headerContentType, contentTypeText)
	h.Set(headerAllowOrigin, allowOriginAny)
	w.WriteHeader(status)
	if len(body) > 0 {
		// Отказ записи — ушедший клиент: статус уже отдан, второго ответа
		// не будет, а соединение net/http закроет сам.
		//
		// G705 видит путь от запроса к телу, и он есть по устройству:
		// сообщения, опубликованные порталом, процесс отдаёт подписчику
		// байт в байт (site/content/docs/compatibility/errors.md), в text/plain, без HTML.
		// Экранирование сломало бы контракт, а не закрыло XSS.
		_, _ = w.Write(body) //nolint:gosec // G705: тело — кадры протокола text/plain для pull.js, см. выше
	}
}

// ackReceipt — подтверждение приёма: 200 с пустым телом, отданное до
// исполнения запроса (ADR-0004). PHP ставит таймаут чтения в одну секунду и
// тело не разбирает, поэтому отказ исполнения ему не виден (publicationRefused).
// Одного writeText для подтверждения мало, и обе недостачи видны только на
// живом слушателе:
//
//   - Content-Length: 0 — иначе net/http, не зная размера тела заранее, перейдёт
//     на chunked, и клиент будет ждать закрывающий кусок до конца обработчика;
//   - явная отправка — иначе ответ пролежит в буфере соединения до того же
//     момента, и задержка хранилища превратится в задержку подтверждения.
func ackReceipt(w http.ResponseWriter, log *slog.Logger) {
	w.Header().Set(headerContentLength, "0")
	writeText(w, http.StatusOK, "")
	if err := http.NewResponseController(w).Flush(); err != nil {
		// Молчать о неудаче нельзя (NFR-13): без немедленной отправки
		// подтверждение теряет смысл (ADR-0004).
		log.Warn("ответ о приёме не удалось отправить немедленно", slog.Any("error", err))
	}
}

// writeFrame отдаёт кадр protobuf со статусом 200: отказы уходят текстом
// (writeCode). Заголовки те же, что у текстового ответа, кроме типа тела:
// разрешающий заголовок CORS стоит на каждом ответе (site/content/docs/compatibility/requests.md
// §2.3). Content-Length здесь не объявляется: тело уходит одной записью, и
// net/http посчитает длину сам.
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

// writeCode отдаёт прикладной отказ: тело «<код>: <текст>» в text/plain даже на
// маршрутах с protobuf-ответом, статус — по таблице кода (FR-25).
func writeCode(w http.ResponseWriter, code protocol.Code) {
	writeText(w, code.HTTPStatus(), code.StatusText())
}

// writeResponse отдаёт ответ команды в форме, которую выбрал режим соединения:
// кадр ResponseBatch в binaryMode и текст иначе. Так делает Connection.send
// оригинала (httprequest.js:20-58): маршрут в выборе формы не участвует.
func writeResponse(w http.ResponseWriter, rq *request, resp *pb.Response) error {
	if rq.binary {
		data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{resp}})
		if err != nil {
			// Писать в ответ ещё нечего: ошибка целиком уходит в failRequest, и
			// там её запишут в журнал (NFR-12, NFR-13).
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

// textOf — текстовая форма ответа команды, как у Connection.convertResponse
// оригинала (connection.js:322-345). Сообщения подписки сюда не заходят: у них
// свой путь с курсором и логгером (writeLegacy), а здесь остаётся присутствие
// каналов.
func textOf(resp *pb.Response) (string, error) {
	if body, ok := resp.GetCommand().(*pb.Response_ChannelStats); ok {
		return protocol.EncodeChannelInfos(body.ChannelStats.GetChannels()), nil
	}
	// Форму, которой у текстового режима нет, в пустое тело молча не
	// превращаем: это ошибка сборки ответа (NFR-13).
	return "", fmt.Errorf("ответ команды %T не имеет текстовой формы", resp.GetCommand())
}
