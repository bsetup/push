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

// Закрытие WebSocket-соединения: код, причина и срок ожидания ответного кадра.

// close закрывает соединение прикладным кодом. Значение ниже 1000 в кадре
// закрытия недопустимо и поднимается до 1000; текстовая причина берётся уже от
// поднятого кода — так же, как у оригинала, где getStatusText вызывается после
// подъёма (websocket.js:52-58, FR-18).
func (w *wsSession) close(code protocol.Code) {
	status := protocol.Code(code.CloseCode())
	w.closeFrame(websocket.StatusCode(status), status.StatusText())
}

// closeReason закрывает соединение по причине, названной реестром.
func (w *wsSession) closeReason(r hub.Reason) {
	if code := r.Code(); code != 0 {
		// Вытеснение лимитом max_conn_per_channel — единственная причина с
		// прикладным кодом: 4029 (FR-35, docs/compatibility.md §9.1).
		w.close(code)
		return
	}
	if r == hub.ReasonResync {
		// Шина восстановлена после разрыва, и конверты за разрыв этому
		// соединению не пришли: «служба перезапущена» — клиент переподключится
		// со своим курсором и докачает пропущенное (П4-07, ADR-0044).
		w.closeFrame(websocket.StatusServiceRestart, "")
		return
	}
	if r == hub.ReasonOverflow {
		// Буфер писателя переполнен (ADR-0005). Прикладного кода у этого отказа
		// нет — механизма backpressure у оригинала не было вовсе, — поэтому
		// уходит штатный код транспорта «попробуйте позже»: состояние временное,
		// а пропущенное клиент докачает по mid. Причина пустая: придумывать
		// текст сверх таблицы контракта нельзя (FR-25).
		w.closeFrame(websocket.StatusTryAgainLater, "")
		return
	}
	w.closeFrame(websocket.StatusNormalClosure, "")
}

// closeOnContext закрывает соединение по отмене контекста. Отмена приходит с
// двух сторон, и они различаются: остановка процесса отменяет контекст
// запросов с причиной ErrShutdown, и тогда клиенту уходит 1001
// (docs/compatibility.md §10, ADR-0007); в остальных случаях сессию уже
// закрывает кто-то другой — читатель или отказ, — и второй кадр закрытия
// писать незачем.
func (w *wsSession) closeOnContext() {
	if !shuttingDown(w.rq.http.Context()) {
		return
	}
	w.closeFrame(websocket.StatusGoingAway, "")
}

// closeFrame закрывает соединение кодом status и пишет, если кадр не дошёл.
// Клиент, ушедший раньше, — не отказ (debug); клиент, не ответивший на
// закрытие в срок closeGrace, — отказ закрытия со счётчиком: он жив, но не
// читает (П6-15). Счётчик не шумит от обычных обрывов клиентом.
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

// closeWithin закрывает соединение кадром закрытия, ожидая ответного не
// дольше closeGrace. Библиотека ждёт ответный кадр до пяти секунд, и молчащий
// клиент затягивал на них остановку сверх shutdown_delay (П6-04); срок ставится
// прямо на сокет, поэтому обрывает и запись кадра, и ожидание ответа, после
// чего библиотека закрывает соединение сама — как CloseNow.
func (w *wsSession) closeWithin(status websocket.StatusCode, reason string) error {
	if w.raw != nil {
		// Срок не встаёт только на уже закрытом сокете — тогда и Close ниже
		// вернёт ту же причину, и закрытие о ней расскажет само.
		_ = w.raw.SetDeadline(time.Now().Add(w.srv.closeGrace))
	}
	return w.sock.Close(status, reason)
}

// hijackRecorder — ResponseWriter, запоминающий перехваченное соединение.
// Остальное — заголовки и статус 101 — идёт к обёрнутому как есть.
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
