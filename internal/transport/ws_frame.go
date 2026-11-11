package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Кадр писателя WebSocket: сборка из элементов окна и запись в сокет.

// dispatch кодирует элементы и отправляет их одним кадром в срок limit.
// Возвращает false, когда писать больше некуда и цикл писателя обязан
// закончиться.
func (w *wsSession) dispatch(items []pendingItem, limit time.Duration) bool {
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
	// вечно (см. defaultWSWriteTimeout). Контекст записей писателя
	// (wsSession.writes) отмену сессии не слушает — отмена кадра посреди
	// записи рвёт соединение, а остановке нужно, чтобы начатый кадр и
	// накопленное дошли до 1001 (П4-13), — зато его отменяет переполнение
	// буфера: оно обрывает запись сразу, не дожидаясь срока (П7-03).
	writeCtx, cancel := context.WithTimeout(w.writes, limit)
	defer cancel()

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
//
// Склейка — одним выделением точного размера, когда куски собраны: рост среза
// по куску у больших кадров перевыделяет его почти на каждом куске, и окно из
// восьми кадров по 128 КиБ стоило 4,5 МиБ на мегабайт кадра (СК-203). Окно —
// до половины буфера писателя на соединение (ADR-0043), и при рассылке такой
// мусор умножается на число соединений.
func (w *wsSession) encode(items []pendingItem) (websocket.MessageType, []byte, error) {
	typ := websocket.MessageText
	if w.binary {
		typ = websocket.MessageBinary
	}
	if len(items) == 1 {
		piece, err := w.piece(items[0])
		if err != nil {
			return typ, nil, err
		}
		return typ, piece, nil
	}
	pieces := make([][]byte, 0, len(items))
	for _, it := range items {
		piece, err := w.piece(it)
		if err != nil {
			return typ, nil, err
		}
		pieces = append(pieces, piece)
	}
	return typ, bytes.Join(pieces, nil), nil
}

// piece — кадр одного элемента. Пустой кадр — у элемента нет представления в
// этом формате: ответ команды в текстовом режиме, сообщение без разбираемого
// mid в легаси-формате (поле mid входит в шаблон); о таком пишет журнал.
func (w *wsSession) piece(it pendingItem) ([]byte, error) {
	switch {
	case it.reply != nil && w.binary:
		return protocol.EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{it.reply}})
	case it.reply != nil:
		return w.legacyReply(it.reply), nil
	case w.binary:
		return it.out.Frame()
	}
	data, err := it.out.Legacy()
	if err != nil {
		// Кадр без mid не собрать, поэтому сообщение теряется. Молчать нельзя
		// (NFR-13).
		w.rq.log.Error("сообщение с неразбираемым идентификатором пропущено", slog.Any("error", err))
		return nil, nil
	}
	return data, nil
}

// legacyReply — текстовое представление ответа: поток его сообщений. Других
// ответов в текстовом режиме нет и быть не может: команды клиента
// разбираются только в binaryMode (websocket.js:250-252).
func (w *wsSession) legacyReply(resp *pb.Response) []byte {
	msgs := resp.GetOutgoingMessages().GetMessages()
	if len(msgs) == 0 {
		w.rq.log.Error("ответ без сообщений в текстовом режиме не сериализуется")
		return nil
	}
	stream, _ := legacyStream(msgs, w.rq.log)
	return stream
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
