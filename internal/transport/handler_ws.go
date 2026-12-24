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

func (s *Server) handleWebSocket(w http.ResponseWriter, rq *request) error {
	channels, mid := rq.takeSubscription()
	sess := &wsSession{srv: s, rq: rq, binary: rq.binary, channels: channels, mid: mid}

	// Учёт до апгрейда исключает возврат Shutdown до регистрации сессии (ADR-0007).
	s.sessions.begin()
	defer s.sessions.end()

	// Библиотека скрывает сокет; closeWithin нужен доступ к нему для срока.
	hijacked := &hijackRecorder{ResponseWriter: w}
	sock, err := websocket.Accept(hijacked, acceptable(rq.http), &websocket.AcceptOptions{
		Subprotocols: offered(rq.http),

		CompressionMode: websocket.CompressionDisabled,

		InsecureSkipVerify: true,

		// Библиотека вызывает pong под замком чтения, после инициализации полей сессии.
		OnPongReceived: func(ctx context.Context, _ []byte) { sess.touch(ctx) },
	})
	if err != nil {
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

	sess.serve()

	return nil
}

type wsSession struct {
	srv    *Server
	rq     *request
	sock   *websocket.Conn
	binary bool

	channels, mid string

	raw net.Conn

	conn *hub.Conn

	seen func(*pb.OutgoingMessage) bool

	sender channel.ID

	writes context.Context //nolint:containedctx // ADR-0043: записи писателя не слушают отмену сессии

	backlog []*pb.OutgoingMessage

	// replies передаёт ответы читателя единственному писателю (ADR-0005).
	replies chan *pb.Response

	// renewedAt читает и пишет только колбэк pong.
	renewedAt time.Time

	// pinged устанавливает горутина ping, снимает колбэк pong.
	pinged atomic.Bool
}

func (w *wsSession) serve() {
	// CloseNow страхует обрыв; после штатного закрытия ошибка ожидаема.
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

	w.srv.counters.WebSocketOpened()
	defer w.srv.counters.WebSocketClosed()
	w.srv.metrics.ConnectionOpened(TransportWebSocket)
	defer w.srv.metrics.ConnectionClosed(TransportWebSocket)

	w.conn = sub.Conn
	w.seen = sub.Seen
	w.sender = publicOf(refs)
	w.replies = make(chan *pb.Response)
	w.renewedAt = time.Now()
	// Подписка живёт всю сессию; передача освобождает её ссылку на тела докачки.
	w.backlog, sub.Backlog = sub.Backlog, nil

	session, stop := context.WithCancel(ctx)
	defer stop()

	var background sync.WaitGroup
	background.Add(2)
	go func() {
		defer background.Done()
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
	// Ждём писателя до CloseNow, чтобы он успел отправить кадр закрытия.
	background.Wait()
}

func (w *wsSession) takeBacklog() []*pb.OutgoingMessage {
	backlog := w.backlog
	w.backlog = nil
	return backlog
}

func (w *wsSession) fail(err error) {
	w.close(failCode(w.rq.log, err))
}

func publicOf(refs []channel.Ref) channel.ID {
	for _, ref := range refs {
		if ref.HasPublic {
			return ref.Public
		}
	}
	return channel.ID{}
}
