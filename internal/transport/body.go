package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ReadTimeout оборвал бы long-poll и WebSocket; срок чтения тела снимает
// net/http после дочитывания, прежде чем ответ дождётся батча (ADR-0045).

var errBodyTimeout = errors.New("тело запроса не дочитано в отведённый срок")

var errBodyGone = errors.New("клиент ушёл, не дочитав тело")

// net/http дочитывает непрочитанное тело перед ответом: без срока клиент
// может удерживать соединение. Без тела срок не ставится: он прервал бы
// уже начавшееся фоновое чтение и отменил контекст запроса.
// Hijack снимает срок перед WebSocket-сессией.
func boundBody(w http.ResponseWriter, r *http.Request, timeout time.Duration) {
	if r.ContentLength == 0 {
		return
	}
	// Срок нельзя установить ответу без соединения (тестовый рекордер);
	// HTTP/2 слушатель не согласует (ADR-0077).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
}

// drain: решение о 413 принято по объявленной длине до чтения.
func (s *Server) drain(w http.ResponseWriter, r *http.Request, n int64) {
	// Отказ установки срока — как у boundBody.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyTimeout))
	_, _ = io.CopyN(io.Discard, r.Body, n)
}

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
			return nil, fmt.Errorf("%w (%v)", errBodyGone, err)
		}
	}
	return body, err
}
