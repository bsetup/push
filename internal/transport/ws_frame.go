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

func (w *wsSession) dispatch(items []pendingItem, limit time.Duration) bool {
	typ, data, err := w.encode(items)
	if err != nil {
		w.srv.metrics.WebSocketFailed(wsOpEncode)
		w.fail(err)
		return false
	}
	if len(data) == 0 {
		return true
	}

	// Отмена посреди записи обрывает сокет до отправки 1001.
	// Поэтому запись отменяется при переполнении, но не при остановке сессии.
	writeCtx, cancel := context.WithTimeout(w.writes, limit)
	defer cancel()

	if err := w.sock.Write(writeCtx, typ, data); err != nil {
		w.writeFailed(writeCtx, err)
		return false
	}
	return true
}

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

// Один кадр возвращается без копии; склейка остальных одним выделением
// избегает повторных перевыделений на каждого получателя.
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
		w.rq.log.Error("сообщение с неразбираемым идентификатором пропущено", slog.Any("error", err))
		return nil, nil
	}
	return data, nil
}

func (w *wsSession) legacyReply(resp *pb.Response) []byte {
	msgs := resp.GetOutgoingMessages().GetMessages()
	if len(msgs) == 0 {
		w.rq.log.Error("ответ без сообщений в текстовом режиме не сериализуется")
		return nil
	}
	stream, _ := legacyStream(msgs, w.rq.log)
	return stream
}

func protoSize(m proto.Message) int { return proto.Size(m) }

func peerGone(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		websocket.CloseStatus(err) != -1
}

func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}
