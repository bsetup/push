package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Тело запроса читается в срок server.read_body_timeout (П3-07). Срок
// http.Server.ReadTimeout для этого не годится: он действует на всё
// соединение и обрывал бы и долгие опросы, и WebSocket, — поэтому срок
// ставится обработчиком на время чтения тела. Снимает его сам net/http:
// дочитав тело до конца, он начинает фоновое чтение соединения и сбрасывает
// срок чтения (connReader.startBackgroundRead), — и ответ, который ждёт
// исполнения батча дольше срока, не обрывается (TestReadDeadlineIsClearedAfterBody).

// errBodyTimeout — тело не дочитано в срок: клиент присылает его по байту или
// не присылает вовсе.
var errBodyTimeout = errors.New("тело запроса не дочитано в отведённый срок")

// drain вычитывает и выбрасывает до n байт тела в срок
// server.read_body_timeout — тело, которое уже решено отвергнуть 413. Исход
// чтения не важен: решение принято по объявленной длине, а клиент, не
// дославший тела в срок, получит тот же 413.
func (s *Server) drain(w http.ResponseWriter, r *http.Request, n int64) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	_, _ = io.CopyN(io.Discard, r.Body, n)
}

// readBody читает тело запроса целиком в срок server.read_body_timeout.
// Предел размера стоит раньше — его ставит обвязка (MaxBytesReader, FR-20).
// Ответ без срока чтения (рекордер тестов) читает тело без срока.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	if err != nil && !errors.As(err, &tooLarge) && timedOut(err) {
		return nil, fmt.Errorf("%w (%s)", errBodyTimeout, s.bodyTimeout)
	}
	return body, err
}
