package transport

import (
	"context"
	"log/slog"
	"time"
)

// ping ведёт heartbeat соединения: ping раз в pingInterval, а отсутствие pong к
// моменту следующего ping рвёт соединение (FR-16, docs/compatibility.md §8.1).
//
// Ожидание pong встроено в сам вызов: библиотека шлёт ping и ждёт парный pong
// до истечения контекста, поэтому срок ожидания и есть период — окно
// обнаружения мёртвого клиента выходит тем же, что у оригинала, где проверка
// стоит на следующем тике таймера (websocket.js:135-144).
//
// Полезная нагрузка ping-кадра у оригинала — строка «ws ping»; задать её
// библиотека не позволяет, и на совместимость это не влияет: браузерный
// JavaScript управляющих кадров не видит вовсе, отвечает на них user agent
// (ADR-0016).
func (w *wsSession) ping(ctx context.Context) {
	tick := time.NewTicker(w.srv.pingInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		wait, cancel := context.WithTimeout(ctx, w.srv.pingInterval)
		err := w.sock.Ping(wait)
		cancel()
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			// Сессия и так заканчивается — про её конец расскажет тот, кто его
			// начал.
			return
		}

		// Клиент не ответил: соединение мёртвое. Обрыв жёсткий, без кадра
		// закрытия, — оригинал в этом месте вызывает terminate(), а не close(),
		// и договариваться о закрытии с тем, кто не отвечает, незачем.
		w.rq.log.Warn("pong не пришёл к следующему ping: соединение обрывается",
			slog.Duration("interval", w.srv.pingInterval), slog.Any("error", err))
		if err := w.sock.CloseNow(); err != nil {
			w.rq.log.Debug("обрыв соединения", slog.Any("error", err))
		}
		return
	}
}

// touch продлевает метки присутствия по всем каналам соединения. Вызывается на
// каждый пришедший pong (FR-39, ADR-0009): у оригинала присутствие продлевает
// только первый канал, у нас — все, иначе подписка на несколько каналов
// показывала бы часть из них офлайн при живом клиенте.
func (w *wsSession) touch(ctx context.Context) {
	if w.conn == nil {
		// Pong пришёл раньше, чем состоялась подписка: продлевать ещё нечего.
		return
	}
	if err := w.srv.core.Touch(ctx, w.conn); err != nil {
		// Недоступный Presence делает channelStats неточным, но доставку не
		// затрагивает (docs/architecture.md §9). Молчать нельзя (NFR-13), но
		// и писать на каждый pong каждого соединения незачем: журнал получает
		// одну запись на окно, метрика отказов драйвера — каждый отказ.
		w.srv.repeats.Log(ctx, w.rq.log, slog.LevelError, "presence-pong/"+w.conn.Tenant(),
			"метки присутствия не продлены по pong", slog.Any("error", err))
	}
}
