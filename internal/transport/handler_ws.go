package transport

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// handleWebSocket — маршрут апгрейда: WebSocket-подписка на paths.subws
// (docs/compatibility.md §8). Путь сюда сравнивается точно, в отличие от
// префиксных HTTP-маршрутов (FR-15) — правило живёт в роутере.
//
// Всё, что можно отвергнуть до апгрейда, отвергнуто общей обвязкой запроса:
// признаки протокола v5 (4001), неизвестный арендатор (4025/4036) и частота
// запросов (4029) отвечают обычным статусом HTTP, не доводя дело до 101. Всё
// остальное отвечает уже кодом закрытия — так же, как у оригинала, где
// addToAdapter вызывается на уже установленном соединении.
func (s *Server) handleWebSocket(w http.ResponseWriter, rq *request) error {
	channels, mid := rq.takeSubscription()
	sess := &wsSession{srv: s, rq: rq, binary: rq.binary, channels: channels, mid: mid}

	// Сессия встаёт на учёт до ответа 101 и снимается с возвратом обработчика:
	// остановка процесса обязана дождаться кадра закрытия (ADR-0007), а
	// http.Server.Shutdown перехваченного соединения уже не видит. Учёт после
	// апгрейда оставлял окно, в котором Shutdown вернулся, а сессии на учёте
	// ещё нет (П11-11).
	s.sessions.begin()
	defer s.sessions.end()

	// Сокет перехватывается через обёртку, запоминающую соединение:
	// библиотека его прячет, а закрытие с коротким сроком ставит срок прямо
	// на сокете (closeWithin, П6-04).
	hijacked := &hijackRecorder{ResponseWriter: w}
	sock, err := websocket.Accept(hijacked, acceptable(rq.http), &websocket.AcceptOptions{
		// Первый предложенный подпротокол уходит в ответ, как у ws без
		// handleProtocols (completeUpgrade); разбор — сторожем рукопожатия.
		Subprotocols: offered(rq.http),

		// Сжатие выключено: оригинал поднимает ws.Server с
		// perMessageDeflate: false (docs/compatibility.md §8.1).
		CompressionMode: websocket.CompressionDisabled,

		// Проверка Origin выключена сознательно. Портал и push-сервер живут на
		// разных хостах и портах по самой топологии установки, поэтому Origin
		// браузерного клиента не совпадает с Host никогда, а библиотека такой
		// апгрейд по умолчанию отвергает. Оригинал verifyClient не задаёт вовсе:
		// доступ разграничивают подписи каналов (§3), а не заголовок, который
		// клиент волен не присылать.
		InsecureSkipVerify: true,

		// Метка присутствия продлевается по pong (FR-39, ADR-0009): на ping
		// сервера — всегда, незапрошенным — не чаще срока (ADR-0055). Колбэк
		// библиотека зовёт под своим замком чтения, и поля сессии, заданные
		// до чтения, он читает без гонки.
		OnPongReceived: func(ctx context.Context, _ []byte) { sess.touch(ctx) },
	})
	if err != nil {
		// Ответ библиотека уже написала сама; молчать об отказе нельзя (NFR-13).
		s.metrics.WebSocketFailed(wsOpUpgrade)
		rq.log.Warn("апгрейд WebSocket не состоялся", slog.Any("error", err))
		return nil
	}

	if s.acceptPause != nil {
		s.acceptPause()
	}

	sess.sock = sock
	sess.raw = hijacked.conn
	sess.setReadLimit(sock)

	// Соединение живёт, пока обработчик не вернулся: после апгрейда net/http за
	// сокетом больше не следит, и возврат отсюда рвёт связь.
	sess.serve()

	// Отказ в ответ уже не написать — статус ушёл вместе со 101, а форма отказа
	// у этого транспорта другая (кадр закрытия). Наверх ошибки не возвращаются
	// вовсе: их отдаёт клиенту сама сессия.
	return nil
}

// acceptable — запрос в том виде, в котором его примет библиотека. Версию,
// которую ws принимает иначе чем «13» (8, «13.0», «0xd» — сторож рукопожатия
// уже проверил, что Number() JS даёт 8 или 13), библиотека знает только как
// «13» и отвечала бы 400 (аудит П2-09): кадры у версий 8 и 13 одни, и ws их не
// различает. Апгрейд по HTTP/1.0 ws тоже принимает, а библиотека отвечала бы
// 426. Строку статуса 101 net/http при этом пишет версией исходного запроса —
// «HTTP/1.0 101», а ws пишет «HTTP/1.1 101»; клиент WebSocket смотрит на код и
// заголовки (ADR-0052).
func acceptable(r *http.Request) *http.Request {
	if joinedHeader(r, "Sec-WebSocket-Version") == "13" && r.ProtoAtLeast(1, 1) {
		return r
	}
	r = r.Clone(r.Context())
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.1", 1, 1
	return r
}

// offered — подпротокол, который ответ на апгрейд назовёт: первый
// предложенный клиентом, если он есть.
func offered(r *http.Request) []string {
	if first, ok := firstSubprotocol(r); ok && first != "" {
		return []string{first}
	}
	return nil
}

// wsSession — одно WebSocket-соединение: сокет, его подписка в реестре и режим
// кодирования. Библиотека спрятана здесь (ADR-0016): обработчик, писатель и
// читатель обращаются к сокету только через методы этого типа.
type wsSession struct {
	srv    *Server
	rq     *request
	sock   *websocket.Conn
	binary bool

	// channels и mid — CHANNEL_ID и курсор из query: разобранный query
	// сессия не держит (takeSubscription).
	channels, mid string

	// raw — перехваченный сокет под библиотекой: на нём ставится срок
	// закрытия (closeWithin). nil, если перехват шёл мимо обёртки.
	raw net.Conn

	// conn — соединение в реестре. Появляется после подписки; до неё сессия ещё
	// никому не адресуема.
	conn *hub.Conn

	// seen — живые сообщения, уже отданные докачкой или курсором клиента
	// (push.Subscription.Seen): писатель их пропускает (ADR-0039).
	seen func(*pb.OutgoingMessage) bool

	// sender — публичный канал соединения: сервер подставит его в Sender.id
	// сообщений, опубликованных этим клиентом (FR-12).
	sender channel.ID

	// writes — контекст записей писателя (write): отмену сессии не слушает,
	// отменяется переполнением буфера.
	writes context.Context

	// backlog — докачка до её отправки писателем (takeBacklog).
	backlog []*pb.OutgoingMessage

	// replies — ответы команд клиента по дороге к писателю. Отдельная очередь
	// нужна потому, что писатель у соединения один (ADR-0005), а источников
	// исходящего два: рассылка через реестр и ответы читателя.
	replies chan *pb.Response

	// renewedAt — когда метки присутствия соединения продлены последний раз:
	// подпиской или pong. Читает и пишет только колбэк pong (touch).
	renewedAt time.Time

	// pinged — ping сервера ждёт pong: первый пришедший pong продлевает метки
	// вне срока (ADR-0055). Ставит горутина ping, снимает колбэк pong.
	pinged atomic.Bool
}

// serve ведёт соединение от подписки до закрытия. Порядок проверок повторяет
// addToAdapter оригинала: каналы (4010), затем докачка по курсору (4011), затем
// регистрация в реестре (application.js:116-164).
func (w *wsSession) serve() {
	// Страховка обрыва: обычно соединение к этому моменту уже закрыто кадром
	// или писателем, и CloseNow отвечает ошибкой закрытого — она не отказ.
	defer func() { _ = w.sock.CloseNow() }()

	refs, err := w.rq.tenant.Verifier().ParseChannelID(w.channels, true)
	if err != nil {
		w.fail(err)
		return
	}

	ctx := w.rq.http.Context()
	sub, err := w.srv.core.Subscribe(ctx, push.SubscribeRequest{
		Tenant: w.rq.tenant,
		Refs:   refs,
		Cursor: w.srv.parseCursor(w.rq, w.mid, TransportWebSocket),
	})
	if err != nil {
		w.fail(err)
		return
	}
	defer w.srv.core.Unsubscribe(sub.Conn)

	// Соединение живо, пока жива сессия: счёт идёт с регистрации в реестре и до
	// снятия с учёта, как incrementConnection оригинала (adapter.js:29,101).
	w.srv.counters.WebSocketOpened()
	defer w.srv.counters.WebSocketClosed()
	w.srv.metrics.ConnectionOpened(TransportWebSocket)
	defer w.srv.metrics.ConnectionClosed(TransportWebSocket)

	w.conn = sub.Conn
	w.seen = sub.Seen
	w.sender = publicOf(refs)
	w.replies = make(chan *pb.Response)
	// Метки по всем каналам подписка уже поставила (push.Core.Subscribe):
	// незапрошенный pong продлит их не раньше срока (ADR-0055).
	w.renewedAt = time.Now()
	// Докачку держит только писатель и только до отправки: подписка живёт всю
	// сессию — её метод Seen у сессии, — и тела докачки остались бы занятыми
	// на всё время соединения (волна переподключений, Linux-замеры шага 27).
	w.backlog, sub.Backlog = sub.Backlog, nil

	// Читатель живёт в горутине обработчика, писатель — в своей: библиотека
	// допускает конкурентную запись ровно с одним читателем (ADR-0016), а
	// порядок доставки одному подписчику держится на единственности писателя
	// (ADR-0005, NFR-25).
	session, stop := context.WithCancel(ctx)
	defer stop()

	var background sync.WaitGroup
	background.Add(2)
	go func() {
		defer background.Done()
		// Конец писателя — конец сессии: читать в соединение, в которое больше
		// не пишут, незачем.
		defer stop()
		w.write(session, w.takeBacklog())
	}()
	go func() {
		defer background.Done()
		defer stop()
		w.ping(session)
	}()

	w.read(session)
	stop()
	// Ждём фоновые горутины до возврата: отложенный CloseNow иначе оборвал бы
	// сокет раньше, чем писатель успел отправить кадр закрытия.
	background.Wait()
}

// takeBacklog отдаёт докачку писателю и забывает её: дальше она живёт ровно
// столько, сколько параметр писателя, — до отправки кадра.
func (w *wsSession) takeBacklog() []*pb.OutgoingMessage {
	backlog := w.backlog
	w.backlog = nil
	return backlog
}

// fail закрывает соединение кодом отказа. Отображение ошибки в код — общее с
// HTTP-маршрутами (NFR-12), разной остаётся только форма ответа.
func (w *wsSession) fail(err error) {
	w.close(failCode(w.rq.log, err))
}

// publicOf — публичный канал соединения: первая встреченная публичная часть
// списка, как this.publicId оригинала (connection.js:40-50). Отсутствие такой
// части даёт нулевой идентификатор — соединению, которое ничего не публикует,
// он и не нужен (FR-12).
func publicOf(refs []channel.Ref) channel.ID {
	for _, ref := range refs {
		if ref.HasPublic {
			return ref.Public
		}
	}
	return channel.ID{}
}
