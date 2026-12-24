package transport

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"
)

// defaultPongRenewal — не чаще какого срока незапрошенный pong продлевает метки
// присутствия соединения (ADR-0055). Pong в ответ на ping процесса продлевает
// их всегда, поэтому срок держит в узде только клиента, шлющего pong сам.
// Ключа конфигурации у срока нет: четверть defaultPingInterval и меньше
// кратчайшего срока жизни метки (config.MinOnlineTTL + online_delta).
const defaultPongRenewal = 30 * time.Second

// ping ведёт heartbeat соединения: ping раз в pingInterval, а отсутствие pong к
// моменту следующего ping рвёт соединение (FR-16, site/content/docs/compatibility/websocket.md §8.1).
//
// Ожидание pong встроено в сам вызов: библиотека шлёт ping и ждёт парный pong
// до истечения контекста, поэтому срок ожидания равен периоду, и окно
// обнаружения мёртвого клиента выходит тем же по числу периодов, что у
// оригинала, где проверка стоит на следующем тике таймера
// (websocket.js:135-144).
//
// Полезная нагрузка ping-кадра у оригинала — строка «ws ping»; задать её
// библиотека не позволяет, и на совместимость это не влияет: браузерный
// JavaScript управляющих кадров не видит, отвечает на них user agent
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

		// Первый pong после этого ping продлевает метки присутствия, сколько бы
		// ни прошло с прошлого продления (touch): что бы клиент ни слал между
		// ping, штатный цикл держит метку живой.
		w.pinged.Store(true)
		wait, cancel := context.WithTimeout(ctx, w.srv.pingInterval)
		err := w.sock.Ping(wait)
		cancel()
		if err == nil {
			continue
		}
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			// Сессия и так заканчивается, про её конец расскажет тот, кто его
			// начал. Закрытое соединение тоже конец сессии, а не молчащий
			// клиент: его закрыл клиент или писатель, пока ping ждал pong, а
			// отмена сессии приходит позже, когда вернётся читатель.
			return
		}

		// Клиент не ответил: соединение мёртвое. Обрыв жёсткий, без кадра
		// закрытия: оригинал в этом месте вызывает terminate(), а не close(),
		// и договариваться о закрытии с тем, кто не отвечает, незачем.
		w.rq.log.Warn("pong не пришёл к следующему ping: соединение обрывается",
			slog.Duration("interval", w.srv.pingInterval), slog.Any("error", err))
		if err := w.sock.CloseNow(); err != nil {
			w.rq.log.Debug("обрыв соединения", slog.Any("error", err))
		}
		return
	}
}

// touch продлевает метки присутствия по всем каналам соединения (FR-39,
// ADR-0009): у оригинала присутствие продлевает только первый канал, у нас —
// все, иначе подписка на несколько каналов показывала бы часть из них офлайн
// при живом клиенте.
//
// Продлевает не каждый pong (ADR-0055). Первый pong после ping процесса
// продлевает всегда: так метка живёт от ping до ping. Незапрошенный pong
// продлевает не чаще раза в pongRenewal: RFC 6455 позволяет клиенту слать их
// сколько угодно, и без срока кадр в шесть байт стоил бы записи по всем
// каналам соединения в общий Presence. Лишний pong только считается метрикой
// (PongSkipped).
//
// Колбэк pong библиотека зовёт под своим замком чтения, из цикла чтения или
// из ожидания ответного кадра закрытия, поэтому renewedAt читается и пишется
// без своей синхронизации; pinged ставит горутина ping.
func (w *wsSession) touch(ctx context.Context) {
	if w.conn == nil {
		// Pong пришёл раньше, чем состоялась подписка: продлевать ещё нечего.
		return
	}
	now := time.Now()
	if !w.pinged.Swap(false) && now.Sub(w.renewedAt) < w.srv.pongRenewal {
		w.srv.metrics.PongSkipped()
		return
	}
	w.renewedAt = now
	if err := w.srv.core.Touch(ctx, w.conn); err != nil {
		// Недоступный Presence делает channelStats неточным, но доставку не
		// затрагивает (site/content/docs/architecture/failures.md §9). Молчать нельзя (NFR-13), но
		// и писать на каждый pong каждого соединения незачем: журнал получает
		// одну запись на окно, метрика отказов драйвера — каждый отказ.
		w.srv.repeats.Log(ctx, w.rq.log, slog.LevelError, "presence-pong/"+w.conn.Tenant(),
			"метки присутствия не продлены по pong", slog.Any("error", err))
	}
}
