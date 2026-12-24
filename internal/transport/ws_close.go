package transport

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
)

func (w *wsSession) close(code protocol.Code) {
	status := protocol.Code(code.CloseCode())
	w.closeFrame(websocket.StatusCode(status), status.StatusText())
}

func (w *wsSession) closeReason(r hub.Reason) {
	if code := r.Code(); code != 0 {
		w.close(code)
		return
	}
	if r == hub.ReasonResync {
		w.closeFrame(websocket.StatusServiceRestart, "")
		return
	}
	if r == hub.ReasonOverflow {
		w.closeFrame(websocket.StatusTryAgainLater, "")
		return
	}
	w.closeFrame(websocket.StatusNormalClosure, "")
}

func (w *wsSession) closeOnContext() {
	if !shuttingDown(w.rq.http.Context()) {
		return
	}
	w.closeFrame(websocket.StatusGoingAway, "")
}

func (w *wsSession) closeFrame(status websocket.StatusCode, reason string) {
	err := w.closeWithin(status, reason)
	switch {
	case err == nil, peerGone(err):
		if err != nil {
			w.rq.log.Debug("кадр закрытия не отправлен: клиент ушёл",
				slog.Int("code", int(status)), slog.Any("error", err))
		}
	case timedOut(err):
		w.srv.metrics.WebSocketFailed(wsOpClose)
		w.rq.log.Debug("клиент не ответил на закрытие в отведённый срок",
			slog.Int("code", int(status)), slog.Duration("grace", w.srv.closeGrace))
	default:
		w.srv.metrics.WebSocketFailed(wsOpClose)
		w.rq.log.Warn("кадр закрытия не отправлен", slog.Int("code", int(status)), slog.Any("error", err))
	}
}

// Срок сокета ограничивает ожидание Close библиотеки при остановке (ADR-0042).
func (w *wsSession) closeWithin(status websocket.StatusCode, reason string) error {
	if w.raw != nil {
		// Ошибку SetDeadline сообщит последующий Close закрытого сокета.
		_ = w.raw.SetDeadline(time.Now().Add(w.srv.closeGrace))
	}
	return w.sock.Close(status, reason)
}

type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	h.conn = conn
	return conn, rw, err
}

func (h *hijackRecorder) Unwrap() http.ResponseWriter { return h.ResponseWriter }
