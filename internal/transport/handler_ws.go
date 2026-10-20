package transport

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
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
	sess := &wsSession{srv: s, rq: rq, binary: binaryMode(rq.http)}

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
	sock, err := websocket.Accept(hijacked, rq.http, &websocket.AcceptOptions{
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

		// Метка присутствия продлевается на каждый pong (FR-39, ADR-0009).
		// Колбэк вызывается из цикла чтения — той же горутины, что вела
		// подписку, — поэтому поля сессии он читает без гонки.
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

// wsSession — одно WebSocket-соединение: сокет, его подписка в реестре и режим
// кодирования. Библиотека спрятана здесь (ADR-0016): обработчик, писатель и
// читатель обращаются к сокету только через методы этого типа.
type wsSession struct {
	srv    *Server
	rq     *request
	sock   *websocket.Conn
	binary bool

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

	// replies — ответы команд клиента по дороге к писателю. Отдельная очередь
	// нужна потому, что писатель у соединения один (ADR-0005), а источников
	// исходящего два: рассылка через реестр и ответы читателя.
	replies chan *pb.Response
}

// serve ведёт соединение от подписки до закрытия. Порядок проверок повторяет
// addToAdapter оригинала: каналы (4010), затем докачка по курсору (4011), затем
// регистрация в реестре (application.js:116-164).
func (w *wsSession) serve() {
	defer func() { _ = w.sock.CloseNow() }()

	refs, err := w.rq.tenant.Verifier().ParseChannelID(w.rq.http.URL.Query().Get(paramChannelID), true)
	if err != nil {
		w.fail(err)
		return
	}

	ctx := w.rq.http.Context()
	sub, err := w.srv.core.Subscribe(ctx, push.SubscribeRequest{
		Tenant: w.rq.tenant,
		Refs:   refs,
		Cursor: parseCursor(w.rq.http.URL.Query().Get(paramMessageID), w.rq.log),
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
		w.write(session, sub.Backlog)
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

// fail закрывает соединение кодом отказа. Отображение ошибки в код — общее с
// HTTP-маршрутами (NFR-12), разной остаётся только форма ответа.
func (w *wsSession) fail(err error) {
	w.close(failCode(w.rq.log, err))
}

// close закрывает соединение прикладным кодом. Значение ниже 1000 в кадре
// закрытия недопустимо и поднимается до 1000; текстовая причина берётся уже от
// поднятого кода — так же, как у оригинала, где getStatusText вызывается после
// подъёма (websocket.js:52-58, FR-18).
func (w *wsSession) close(code protocol.Code) {
	status := protocol.Code(code.CloseCode())
	if err := w.closeWithin(websocket.StatusCode(status), status.StatusText()); err != nil {
		// Закрытие не доехало до клиента — связь уже разорвана или писать в неё
		// некому. Молчать нельзя (NFR-13), но и делать из этого отказ нечего.
		w.srv.metrics.WebSocketFailed(wsOpClose)
		w.rq.log.Debug("кадр закрытия не отправлен",
			slog.Int("code", int(status)), slog.Any("error", err))
	}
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

// closeWithin закрывает соединение кадром закрытия, ожидая ответного не
// дольше closeGrace. Библиотека ждёт ответный кадр до пяти секунд, и молчащий
// клиент затягивал на них остановку сверх shutdown_delay (П6-04); срок ставится
// прямо на сокет, поэтому обрывает и запись кадра, и ожидание ответа, после
// чего библиотека закрывает соединение сама — как CloseNow.
func (w *wsSession) closeWithin(status websocket.StatusCode, reason string) error {
	if w.raw != nil {
		_ = w.raw.SetDeadline(time.Now().Add(w.srv.closeGrace))
	}
	return w.sock.Close(status, reason)
}

// hijackRecorder — ResponseWriter, запоминающий перехваченное соединение.
// Остальное — заголовки и статус 101 — идёт к обёрнутому как есть.
type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	h.conn = conn
	return conn, rw, err
}

func (h *hijackRecorder) Unwrap() http.ResponseWriter { return h.ResponseWriter }
