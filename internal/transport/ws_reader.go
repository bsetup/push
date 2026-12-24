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

// read вычитывает кадры клиента до конца соединения. Читать обязательно даже
// там, где кадры клиента не обрабатываются: управляющие кадры (ping, pong,
// close) разбираются библиотекой в том же цикле чтения, и без него не пришёл бы
// ни pong, ни закрытие.
//
// Контекст самого чтения не отменяется: отмена в разгар чтения кадра оставляет
// поток в неопределённом состоянии, и библиотека обрывает соединение сразу, а
// плановая остановка не успела бы отдать клиенту 1001 (site/content/docs/compatibility/websocket.md
// §10). Читатель заканчивается закрытием сокета, а закрывает его писатель;
// ctx остаётся сроком жизни самой сессии.
func (w *wsSession) read(ctx context.Context) {
	for {
		typ, data, err := w.sock.Read(context.WithoutCancel(ctx))
		if err != nil {
			if errors.Is(err, websocket.ErrMessageTooBig) {
				// Кадр клиента сверх max_payload: библиотека уже закрыла
				// соединение кодом 1009. Это отказ клиента, видимый
				// эксплуатанту: warn и счётчик, а не debug. Клиент с подписью
				// своего канала повторяет его по кругу (переподключение и
				// кадр), поэтому журнал получает одну запись на окно по
				// арендатору, а метрика считает каждый отказ.
				w.srv.metrics.WebSocketFailed(wsOpTooBig)
				w.srv.repeats.Log(ctx, w.rq.log, slog.LevelWarn, "frame-too-big/"+w.rq.tenant.ID,
					"кадр клиента больше предела: соединение закрыто кодом 1009",
					slog.Int("limit", w.srv.core.MaxPayload(w.rq.tenant)))
				return
			}
			// Клиент ушёл, связь оборвалась или соединение закрыто нами же —
			// это конец сессии, а не отказ (NFR-13: причина в журнале есть).
			w.rq.log.Debug("чтение соединения прекращено", slog.Any("error", err))
			return
		}
		if !w.binary {
			// Вне binaryMode оригинал обработчик входящих кадров не подключает
			// (websocket.js:23-26): соединение работает только на приём.
			// Молча выбрасывать кадр всё же нельзя: портал, приславший его,
			// иначе не узнает о рассинхроне настройки (NFR-13). Кадры шлёт
			// клиент потоком, поэтому журнал получает одну запись на окно по
			// арендатору, а метрика считает каждый кадр.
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

// command исполняет один батч команд клиента. Возвращает false, когда сессия
// закончена: отказ на этом транспорте закрывает соединение, а не отвечает
// статусом (application.js:301-357).
func (w *wsSession) command(ctx context.Context, data []byte) bool {
	// Кадр команды — тот же запрос, что POST /rest/: тот же недоверенный
	// источник, тот же батч и тот же разбор. Ограничитель частоты считает его
	// наравне с POST /rest/, тем же классом маршрута и в той же корзине
	// источника: иначе включённый лимит обходился бы одним соединением
	// (ADR-0058). Порядок как у обвязки запроса: частота раньше публичного
	// канала и разбора, отказ отображает failCode (4029, NFR-12).
	if err := w.srv.core.Allow(w.rq.tenant, specRest.class, clientKey(w.rq.client)); err != nil {
		w.srv.rateLimited(w.rq, specWS, err)
		w.fail(err)
		return false
	}
	if w.rq.trust == push.Untrusted && w.sender.IsZero() {
		// Публичный канал соединения проверяется раньше разбора кадра, как у
		// оригинала: 4012 стоит до RequestBatch.decode
		// (application.js:304-327). То же проверит и Prepare, но после
		// разбора, и неразбираемый кадр получил бы 4013.
		w.fail(fmt.Errorf("%w: недоверенное соединение обязано иметь публичный канал", push.ErrPublicChannelRequired))
		return false
	}
	batch := &pb.RequestBatch{}
	if err := protocol.DecodeFrame(data, batch); err != nil {
		// Само тело в текст ошибки не попадает: оно принадлежит порталу
		// (NFR-22), и ошибка protobuf его не содержит.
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
		// Сюда же приходит и тело публикации, которое не одно JSON-значение:
		// кадр WebSocket недоверен, и ядро такое тело отвергает кодом 4013, а
		// не публикует с предупреждением FR-23 (ADR-0057).
		w.fail(err)
		return false
	}

	// Подтверждения приёма у этого транспорта нет: close(200) оригинала стоит
	// под условием type === "httprequest" (application.js:378-381). Поэтому
	// двухфазность здесь не нужна, есть только исполнение.
	//
	// Ожидание идёт на контексте сессии: клиент, закрывший соединение сразу за
	// кадром, прерывает только его, а сообщение уже стоит в конвейере
	// арендатора и исполнится без ожидающего (см. Core.execute, ADR-0039).
	// Кадры одного клиента встают в конвейер в порядке чтения, поэтому их
	// порядок держится и так.
	answer, err := plan.Run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// Сессия кончается: отвечать некому, а публикация не отказала —
			// она исполняется без ожидающего.
			return false
		}
		if !plan.HasAnswer() {
			// Публикация. Отказ издателю виден только в журнале (ADR-0004,
			// см. publishFailed): соединение из-за него не рвётся, потому что
			// клиент на нём ещё и подписан, и разрыв стоил бы ему доставки.
			publishFailed(w.rq.log, err)
			return true
		}
		w.fail(err)
		return false
	}

	// Ответ уходит через того же писателя, что и доставка, и коалесцируется
	// наравне с ней: у оригинала getChannelStats зовёт connection.send
	// (application.js:563-569).
	for _, resp := range answer.GetResponses() {
		select {
		case w.replies <- resp:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// setReadLimit ставит предел размера входящего кадра. Он совпадает с
// max_payload тела HTTP-запроса: оригинал поднимает ws.Server с этим
// значением (server.js:58-65, FR-20). Превышение библиотека закрывает сама
// кодом 1009.
func (w *wsSession) setReadLimit(sock *websocket.Conn) {
	if limit := w.srv.core.MaxPayload(w.rq.tenant); limit > 0 {
		sock.SetReadLimit(int64(limit))
	}
}
