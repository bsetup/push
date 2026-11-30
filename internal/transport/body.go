package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Тело запроса читается в срок server.read_body_timeout (ADR-0045, п. 1).
// http.Server.ReadTimeout для этого не годится: он действует на всё
// соединение и оборвал бы долгие опросы и WebSocket. Срок ставится на время
// чтения тела: роутером запросу с телом (boundBody) и обработчиком перед
// чтением. Снимает его net/http: дочитав тело, он начинает фоновое чтение
// соединения и сбрасывает срок (connReader.startBackgroundRead), поэтому
// ответ, который ждёт исполнения батча дольше срока, не обрывается
// (TestReadDeadlineIsClearedAfterBody).

// errBodyTimeout — тело не дочитано в срок: клиент присылает его по байту или
// не присылает.
var errBodyTimeout = errors.New("тело запроса не дочитано в отведённый срок")

// errBodyGone — тело оборвал ушедший клиент: соединение закрыто или сброшено,
// тело не дочитано. Это не отказ сервера, и в журнале ему место на debug, как
// уходу клиента в WebSocket (peerGone, ws_frame.go).
var errBodyGone = errors.New("клиент ушёл, не дочитав тело")

// boundBody ставит срок чтения тела запросу с телом ещё до маршрута. Тело,
// которого обработчик не читает (отказ, ясный до тела, ответ мимо маршрутов,
// отказ апгрейду до 101), net/http дочитывает сам перед ответом, до 256 КиБ.
// Без срока недосланное тело держало бы ответ, соединение и его горутину,
// пока клиент не уйдёт; со сроком дочитывание обрывается, ответ уходит и
// соединение закрывается. В WebSocket-сессию срок не переходит: Hijack снимает
// сроки сокета. Запросу без тела срок не ставится: net/http уже начал фоновое
// чтение соединения, и срок оборвал бы его отменой контекста запроса, которую
// обработчик принял бы за уход клиента.
func boundBody(w http.ResponseWriter, r *http.Request, timeout time.Duration) {
	if r.ContentLength == 0 {
		return
	}
	// Срок не ставится только на ответ без соединения (рекордер тестов): тело
	// читается без срока. HTTP/2 слушатель не согласует (ADR-0077): срок в нём
	// действовал бы на поток, а не на соединение, и 408 с Connection: close
	// (ADR-0045) был бы иным.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
}

// drain вычитывает и выбрасывает до n байт тела, которое уже решено отвергнуть
// кодом 413, в срок server.read_body_timeout. Исход чтения не важен: решение
// принято по объявленной длине, а клиент, не дославший тела в срок, получит
// тот же 413.
func (s *Server) drain(w http.ResponseWriter, r *http.Request, n int64) {
	// Отказ установки срока — как у boundBody.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	_, _ = io.CopyN(io.Discard, r.Body, n)
}

// readBody читает тело запроса целиком в срок server.read_body_timeout.
// Предел размера стоит раньше: его ставит обвязка (MaxBytesReader, FR-20).
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	// Отказ установки срока — как у boundBody.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	if err != nil && !errors.As(err, &tooLarge) {
		if timedOut(err) {
			return nil, fmt.Errorf("%w (%s)", errBodyTimeout, s.bodyTimeout)
		}
		if peerGone(err) {
			// Ушедший клиент — не отказ сервера; отображение — в failRequest.
			return nil, fmt.Errorf("%w (%v)", errBodyGone, err)
		}
	}
	return body, err
}
