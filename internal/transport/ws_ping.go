package transport

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"
)

const defaultPongRenewal = 30 * time.Second

// Ping ждёт pong внутри вызова; срок в один период сохраняет окно
// обнаружения оригинала (websocket.js:135-144).
func (w *wsSession) ping(ctx context.Context) {
	tick := time.NewTicker(w.srv.pingInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		w.pinged.Store(true)
		wait, cancel := context.WithTimeout(ctx, w.srv.pingInterval)
		err := w.sock.Ping(wait)
		cancel()
		if err == nil {
			continue
		}
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			// Сокет может закрыться до отмены контекста читателем.
			return
		}

		w.rq.log.Warn("pong не пришёл к следующему ping: соединение обрывается",
			slog.Duration("interval", w.srv.pingInterval), slog.Any("error", err))
		if err := w.sock.CloseNow(); err != nil {
			w.rq.log.Debug("обрыв соединения", slog.Any("error", err))
		}
		return
	}
}

// Первый pong после ping продлевает метку; остальные ограничены по частоте
// ради защиты Presence (ADR-0055). Колбэк вызывается под замком чтения
// библиотеки, поэтому renewedAt не требует отдельной синхронизации.
func (w *wsSession) touch(ctx context.Context) {
	if w.conn == nil {
		return
	}
	now := time.Now()
	if !w.pinged.Swap(false) && now.Sub(w.renewedAt) < w.srv.pongRenewal {
		w.srv.metrics.PongSkipped()
		return
	}
	w.renewedAt = now
	if err := w.srv.core.Touch(ctx, w.conn); err != nil {
		w.srv.repeats.Log(ctx, w.rq.log, slog.LevelError, "presence-pong/"+w.conn.Tenant(),
			"метки присутствия не продлены по pong", slog.Any("error", err))
	}
}
