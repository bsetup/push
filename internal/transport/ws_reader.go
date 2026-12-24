package transport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Чтение нужно и в текстовом режиме: библиотека обрабатывает в нём pong и close.
// Отмена посреди кадра обрывает сокет до 1001; чтение завершает
// закрытие сокета писателем.
func (w *wsSession) read(ctx context.Context) {
	for {
		typ, data, err := w.sock.Read(context.WithoutCancel(ctx))
		if err != nil {
			if errors.Is(err, websocket.ErrMessageTooBig) {
				// Клиент может повторять этот отказ при каждом переподключении.
				w.srv.metrics.WebSocketFailed(wsOpTooBig)
				w.srv.repeats.Log(ctx, w.rq.log, slog.LevelWarn, "frame-too-big/"+w.rq.tenant.ID,
					"кадр клиента больше предела: соединение закрыто кодом 1009",
					slog.Int("limit", w.srv.core.MaxPayload(w.rq.tenant)))
				return
			}
			w.rq.log.Debug("чтение соединения прекращено", slog.Any("error", err))
			return
		}
		if !w.binary {
			w.srv.metrics.ClientInputRejected(InputTextFrame)
			w.srv.repeats.Log(ctx, w.rq.log, slog.LevelWarn, "text-frame/"+w.rq.tenant.ID,
				"кадр клиента вне binaryMode не обрабатывается",
				slog.Int("type", int(typ)), slog.Int("bytes", len(data)))
			continue
		}
		if !w.command(ctx, data) {
			return
		}
	}
}

func (w *wsSession) command(ctx context.Context, data []byte) bool {
	// Общая корзина с POST /rest/ не даёт обойти лимит через WebSocket (ADR-0058).
	if err := w.srv.core.Allow(w.rq.tenant, specRest.class, clientKey(w.rq.client)); err != nil {
		w.srv.rateLimited(w.rq, specWS, err)
		w.fail(err)
		return false
	}
	if w.rq.trust == push.Untrusted && w.sender.IsZero() {
		// Проверка до разбора сохраняет приоритет 4012 над 4013
		// (application.js:304-327).
		w.fail(fmt.Errorf("%w: недоверенное соединение обязано иметь публичный канал", push.ErrPublicChannelRequired))
		return false
	}
	batch := &pb.RequestBatch{}
	if err := protocol.DecodeFrame(data, batch); err != nil {
		w.fail(fmt.Errorf("%w: %v", push.ErrWrongRequestData, err))
		return false
	}

	plan, err := w.srv.core.Prepare(push.PublishRequest{
		Tenant: w.rq.tenant,
		Trust:  w.rq.trust,
		Batch:  batch,
		Sender: w.sender,
	})
	if err != nil {
		w.fail(err)
		return false
	}

	// Отмена ожидания сессией не отменяет публикацию в конвейере
	// арендатора (ADR-0039).
	answer, err := plan.Run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		if !plan.HasAnswer() {
			// Отказ публикации не разрывает подписку клиента (ADR-0004).
			publishFailed(w.rq.log, err)
			return true
		}
		w.fail(err)
		return false
	}

	for _, resp := range answer.GetResponses() {
		select {
		case w.replies <- resp:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func (w *wsSession) setReadLimit(sock *websocket.Conn) {
	if limit := w.srv.core.MaxPayload(w.rq.tenant); limit > 0 {
		sock.SetReadLimit(int64(limit))
	}
}
