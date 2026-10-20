package transport

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"syscall"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Кадр писателя WebSocket: сборка из элементов окна и запись в сокет.

// dispatch кодирует элементы и отправляет их одним кадром. Возвращает false,
// когда писать больше некуда и цикл писателя обязан закончиться.
func (w *wsSession) dispatch(ctx context.Context, items []pendingItem) bool {
	typ, data, err := w.encode(items)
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
	// вечно (см. defaultWSWriteTimeout). Отмену сессии запись не слушает:
	// отмена кадра посреди записи рвёт соединение, а остановке нужно, чтобы
	// начатый кадр и накопленное дошли до 1001 (П4-13). Переполнение буфера,
	// наоборот, обрывает запись сразу, не дожидаясь срока (П7-03): соединение
	// уже снято, а кадр в записи держит память.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.srv.wsWriteTimeout)
	defer cancel()
	stop := context.AfterFunc(w.conn.Context(), func() {
		if w.conn.Reason() == hub.ReasonOverflow {
			cancel()
		}
	})
	defer stop()

	if err := w.sock.Write(writeCtx, typ, data); err != nil {
		w.writeFailed(writeCtx, err)
		return false
	}
	return true
}

// writeFailed пишет, почему кадр не ушёл. Клиент, ушедший сам, — конец
// сессии, а не отказ (debug, без метрики); клиент, переставший читать, — отказ
// с записью warn и счётчиком (П6-15); обрыв по переполнению и по остановке
// сообщают реестр и остановка.
func (w *wsSession) writeFailed(writeCtx context.Context, err error) {
	switch {
	case w.conn.Reason() == hub.ReasonOverflow:
		w.rq.log.Debug("запись оборвана: буфер писателя переполнен", slog.Any("error", err))
	case errors.Is(writeCtx.Err(), context.DeadlineExceeded):
		w.srv.metrics.WebSocketFailed(wsOpWrite)
		w.rq.log.Warn("клиент не читает: кадр не записан в отведённый срок, соединение обрывается",
			slog.Duration("timeout", w.srv.wsWriteTimeout))
	default:
		w.rq.log.Debug("кадр не отправлен", slog.Any("error", err))
	}
}

// encode собирает кадр того формата, который выбран при апгрейде:
// ResponseBatch в binaryMode и легаси-текстовый поток иначе (FR-21, FR-22).
// Одно сообщение уходит своим кадром, общим для всех его получателей, без
// копии (П7-02); несколько — склейкой этих кадров.
func (w *wsSession) encode(items []pendingItem) (websocket.MessageType, []byte, error) {
	typ := websocket.MessageText
	if w.binary {
		typ = websocket.MessageBinary
	}
	if len(items) == 1 && items[0].out != nil {
		data, ok := w.piece(items[0])
		if ok {
			return typ, data, nil
		}
		return typ, nil, nil
	}

	var data []byte
	for _, it := range items {
		if it.reply != nil && w.binary {
			frame, err := protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{it.reply}})
			if err != nil {
				return typ, nil, err
			}
			data = append(data, frame...)
			continue
		}
		if piece, ok := w.piece(it); ok {
			data = append(data, piece...)
		}
	}
	return typ, data, nil
}

// piece — кадр одного элемента. Ответ команды в текстовом режиме
// представления не имеет, кроме ответа подписки — потока сообщений.
func (w *wsSession) piece(it pendingItem) ([]byte, bool) {
	if it.out == nil {
		return w.legacyReply(it.reply)
	}
	var (
		data []byte
		err  error
	)
	if w.binary {
		data, err = it.out.Frame()
	} else {
		data, err = it.out.Legacy()
	}
	if err != nil {
		// Кадр без mid не собрать — поле входит в шаблон, — поэтому
		// сообщение теряется. Молчать нельзя (NFR-13).
		w.rq.log.Error("сообщение с неразбираемым идентификатором пропущено", slog.Any("error", err))
		return nil, false
	}
	return data, true
}

// legacyReply — текстовое представление ответа: поток его сообщений. Других
// ответов в текстовом режиме нет и быть не может: команды клиента
// разбираются только в binaryMode (websocket.js:250-252).
func (w *wsSession) legacyReply(resp *pb.Response) ([]byte, bool) {
	msgs := resp.GetOutgoingMessages().GetMessages()
	if len(msgs) == 0 {
		w.rq.log.Error("ответ без сообщений в текстовом режиме не сериализуется")
		return nil, false
	}
	stream, _ := legacyStream(msgs, w.rq.log)
	return []byte(stream), true
}

// protoSize — размер ответа в кадре.
func protoSize(m proto.Message) int { return proto.Size(m) }

// peerGone отвечает, означает ли ошибка, что клиент ушёл сам: соединение
// закрыто, сброшено или клиент прислал кадр закрытия. Это конец сессии, а не
// отказ сервера.
func peerGone(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		websocket.CloseStatus(err) != -1
}

// timedOut отвечает, истёк ли срок операции с сокетом.
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}
