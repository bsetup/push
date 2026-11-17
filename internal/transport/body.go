package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Тело запроса читается в срок server.read_body_timeout. Срок
// http.Server.ReadTimeout для этого не годится: он действует на всё
// соединение и обрывал бы и долгие опросы, и WebSocket, — поэтому срок
// ставится на время чтения тела: роутером всякому запросу с телом (boundBody)
// и обработчиком перед чтением. Снимает его сам net/http:
// дочитав тело до конца, он начинает фоновое чтение соединения и сбрасывает
// срок чтения (connReader.startBackgroundRead), — и ответ, который ждёт
// исполнения батча дольше срока, не обрывается (TestReadDeadlineIsClearedAfterBody).

// errBodyTimeout — тело не дочитано в срок: клиент присылает его по байту или
// не присылает вовсе.
var errBodyTimeout = errors.New("тело запроса не дочитано в отведённый срок")

// boundBody ставит срок чтения тела запросу, у которого тело есть, ещё до
// маршрута. Тело, которого обработчик не читает, — отказ, ясный до тела, ответ
// мимо маршрутов, отказ апгрейду до 101, — net/http дочитывает сам перед
// отправкой ответа (до 256 КиБ), и без срока недосланное тело держало бы
// ответ, соединение и его горутину, пока клиент не уйдёт. Со сроком
// дочитывание обрывается, ответ уходит и соединение закрывается. В
// WebSocket-сессию срок не переходит: перехват соединения снимает сроки
// сокета (Hijack). Запросу без тела срок не ставится:
// net/http уже начал фоновое чтение соединения, и срок оборвал бы его —
// отменой контекста запроса, которую обработчик принял бы за уход клиента.
func boundBody(w http.ResponseWriter, r *http.Request, timeout time.Duration) {
	if r.ContentLength == 0 {
		return
	}
	// Срока не ставит только ответ без соединения — рекордер тестов: тогда
	// тело читается без срока. HTTP/2 слушатель не согласует (ADR-0077): в нём
	// срок действовал бы на поток, а не на соединение, и 408 с
	// Connection: close (ADR-0045) был бы иным.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
}

// drain вычитывает и выбрасывает до n байт тела в срок
// server.read_body_timeout — тело, которое уже решено отвергнуть 413. Исход
// чтения не важен: решение принято по объявленной длине, а клиент, не
// дославший тела в срок, получит тот же 413.
func (s *Server) drain(w http.ResponseWriter, r *http.Request, n int64) {
	// Отказ установки срока — как у boundBody.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	_, _ = io.CopyN(io.Discard, r.Body, n)
}

// readBody читает тело запроса целиком в срок server.read_body_timeout.
// Предел размера стоит раньше — его ставит обвязка (MaxBytesReader, FR-20).
// Ответ без срока чтения (рекордер тестов) читает тело без срока.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	// Отказ установки срока — как у boundBody.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	if err != nil && !errors.As(err, &tooLarge) && timedOut(err) {
		return nil, fmt.Errorf("%w (%s)", errBodyTimeout, s.bodyTimeout)
	}
	return body, err
}
