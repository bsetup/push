package transport

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// defaultBatchWindow — окно коалесцирования исходящих сообщений. Значение
// принадлежит внешнему контракту (FR-17, docs/compatibility.md §8.2) и ключа
// конфигурации не имеет: клиент рассчитывает на задержку доставки не больше
// этой величины, а не на настройку эксплуатанта.
const defaultBatchWindow = 400 * time.Millisecond

// write — единственная горутина-писатель соединения (ADR-0005, NFR-25).
// Правило окна повторяет оригинал (websocket.js:34-92): первый ответ уходит
// немедленно и открывает окно, всё пришедшее за окно копится и уходит одним
// кадром по его истечении, после чего окно закрывается — следующий ответ снова
// уходит немедленно.
func (w *wsSession) write(ctx context.Context, backlog []*pb.OutgoingMessage) {
	var (
		pending []*pb.Response
		timer   *time.Timer
		window  <-chan time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		// Конец писателя — конец соединения: читатель ждёт именно закрытия
		// сокета, и без этого он остался бы висеть на чтении навсегда. Уже
		// закрытое соединение вызов не трогает.
		_ = w.sock.CloseNow()
	}()

	send := func(resp *pb.Response) bool {
		if window != nil {
			pending = append(pending, resp)
			return true
		}
		if !w.dispatch(ctx, []*pb.Response{resp}) {
			return false
		}
		timer = time.NewTimer(defaultBatchWindow)
		window = timer.C
		return true
	}

	// Докачка по курсору уходит одним Response со всеми сообщениями — так её
	// собирает addToAdapter оригинала (application.js:150-158) — и открывает
	// окно наравне с любым другим ответом.
	if len(backlog) > 0 && !send(outgoingResponse(backlog)) {
		return
	}

	for {
		select {
		case <-ctx.Done():
			w.closeOnContext()
			return

		case <-w.conn.Done():
			w.closeReason(w.conn.Reason())
			return

		case msg := <-w.conn.Out():
			if w.seen(msg) {
				// Живая копия того, что уже ушло докачкой: соединение встало в
				// реестр раньше чтения истории (ADR-0039).
				continue
			}
			if !send(outgoingResponse([]*pb.OutgoingMessage{msg})) {
				return
			}

		case resp := <-w.replies:
			if !send(resp) {
				return
			}

		case <-window:
			timer, window = nil, nil
			if len(pending) == 0 {
				// Пустое окно кадра не порождает: оригинал не шлёт пустой batch
				// вовсе (websocket.js:80-88).
				continue
			}
			batch := pending
			pending = nil
			if !w.dispatch(ctx, batch) {
				return
			}
		}
	}
}

// dispatch кодирует ответы и отправляет их одним кадром. Возвращает false,
// когда писать больше некуда и цикл писателя обязан закончиться.
func (w *wsSession) dispatch(ctx context.Context, batch []*pb.Response) bool {
	typ, data, err := w.encode(batch)
	if err != nil {
		// Отказ кодирования — отказ сервера, а не запроса: клиент про него
		// узнаёт кодом закрытия 1000, журнал — записью уровня error (NFR-13).
		w.srv.metrics.WebSocketFailed(wsOpEncode)
		w.fail(err)
		return false
	}
	if len(data) == 0 {
		// Кадр без содержимого не отправляется вовсе (websocket.js:112-119):
		// в текстовом режиме его даёт ответ, у которого текстового
		// представления нет.
		return true
	}
	// Срок на запись: клиент, переставший читать, иначе держал бы писателя
	// вечно (см. defaultWSWriteTimeout).
	writeCtx, cancel := context.WithTimeout(ctx, w.srv.wsWriteTimeout)
	defer cancel()
	if err := w.sock.Write(writeCtx, typ, data); err != nil {
		// Клиент ушёл или связь оборвалась — писать больше некому.
		w.srv.metrics.WebSocketFailed(wsOpWrite)
		w.rq.log.Debug("кадр не отправлен", slog.Any("error", err))
		return false
	}
	return true
}

// encode переводит ответы в кадр того формата, который выбран при апгрейде:
// ResponseBatch в binaryMode и легаси-текстовый поток иначе (FR-21, FR-22).
func (w *wsSession) encode(batch []*pb.Response) (websocket.MessageType, []byte, error) {
	if w.binary {
		data, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: batch})
		return websocket.MessageBinary, data, err
	}
	return websocket.MessageText, []byte(w.legacy(batch)), nil
}

// legacy собирает текстовое представление ответов: потоки сообщений подряд, без
// разделителя между кадрами (FR-22, docs/compatibility.md §6.1).
func (w *wsSession) legacy(batch []*pb.Response) string {
	var out strings.Builder
	for _, resp := range batch {
		msgs := resp.GetOutgoingMessages().GetMessages()
		if len(msgs) == 0 {
			// Текстового представления у остальных ответов здесь нет и быть не
			// может: команды клиента разбираются только в binaryMode
			// (websocket.js:250-252), а ответ подписки — это всегда сообщения.
			w.rq.log.Error("ответ без сообщений в текстовом режиме не сериализуется")
			continue
		}
		stream, _ := legacyStream(msgs, w.rq.log)
		out.WriteString(stream)
	}
	return out.String()
}

// closeReason закрывает соединение по причине, названной реестром.
func (w *wsSession) closeReason(r hub.Reason) {
	if code := r.Code(); code != 0 {
		// Вытеснение лимитом max_conn_per_channel — единственная причина с
		// прикладным кодом: 4029 (FR-35, docs/compatibility.md §9.1).
		w.close(code)
		return
	}
	if r == hub.ReasonOverflow {
		// Буфер писателя переполнен (ADR-0005). Прикладного кода у этого отказа
		// нет — механизма backpressure у оригинала не было вовсе, — поэтому
		// уходит штатный код транспорта «попробуйте позже»: состояние временное,
		// а пропущенное клиент докачает по mid. Причина пустая: придумывать
		// текст сверх таблицы контракта нельзя (FR-25).
		w.closeStatus(websocket.StatusTryAgainLater)
		return
	}
	w.closeStatus(websocket.StatusNormalClosure)
}

// closeOnContext закрывает соединение по отмене контекста. Отмена приходит с
// двух сторон, и они различаются: контекст запроса умирает только на остановке
// процесса, и тогда клиенту уходит 1001 (docs/compatibility.md §10, ADR-0007);
// в остальных случаях сессию уже закрывает кто-то другой — читатель или отказ, —
// и второй кадр закрытия писать незачем.
func (w *wsSession) closeOnContext() {
	if !shuttingDown(w.rq.http.Context()) {
		return
	}
	w.closeStatus(websocket.StatusGoingAway)
}

// closeStatus закрывает соединение штатным кодом транспорта — тем, у которого
// прикладного кода протокола нет вовсе, а значит нет и текстовой причины.
func (w *wsSession) closeStatus(status websocket.StatusCode) {
	if err := w.closeWithin(status, ""); err != nil {
		w.srv.metrics.WebSocketFailed(wsOpClose)
		w.rq.log.Debug("кадр закрытия не отправлен",
			slog.Int("code", int(status)), slog.Any("error", err))
	}
}

// outgoingResponse — ответ подписки: сообщения внутри одного Response.
func outgoingResponse(msgs []*pb.OutgoingMessage) *pb.Response {
	return &pb.Response{Command: &pb.Response_OutgoingMessages{
		OutgoingMessages: &pb.OutgoingMessagesResponse{Messages: msgs},
	}}
}
