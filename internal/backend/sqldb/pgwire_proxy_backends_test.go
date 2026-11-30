//go:build backends

package sqldb

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// commitProxy теряет один ответ сервера, но принимает и следующее соединение:
// ошибочный повтор после обрыва должен дойти до СУБД и оставить вторую копию.
type commitProxy struct {
	armed atomic.Bool
	lost  chan struct{}
}

// proxyServer — каркас прокси до живого PostgreSQL: слушает локальный порт,
// принимает подключения клиента и соединяет их с исходным сервером, а парой
// управляет переданный обработчик. Убирает за собой сам: отмена контекста
// рвёт соединения, чтобы зависший на прокси тест не оставлял горутин.
type proxyServer struct {
	upstream string
	url      string
	ctx      context.Context //nolint:containedctx // контекст жизни прокси: отмена рвёт соединения теста
	cancel   context.CancelFunc
	listener net.Listener
	wg       sync.WaitGroup
}

func newProxyServer(t *testing.T, dsn string) *proxyServer {
	t.Helper()

	u, err := url.Parse(dsn)
	require.NoErrorf(t, err, "тесту нужен адрес PostgreSQL в форме URL")
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "прокси должен принять локальное подключение")
	u.Host = listener.Addr().String()
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithCancel(t.Context())
	s := &proxyServer{
		upstream: net.JoinHostPort(u.Hostname(), port),
		url:      u.String(),
		ctx:      ctx,
		cancel:   cancel,
		listener: listener,
	}
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		s.wg.Wait()
	})
	return s
}

// serve принимает подключения до отмены контекста; handle ведёт пару
// соединений и получает closePair для разрыва обеих сторон.
func (s *proxyServer) serve(handle func(client, server net.Conn, closePair func())) {
	s.wg.Go(func() {
		for {
			client, err := s.listener.Accept()
			if err != nil {
				return
			}
			s.wg.Go(func() {
				defer func() { _ = client.Close() }()
				server, err := (&net.Dialer{}).DialContext(s.ctx, "tcp", s.upstream)
				if err != nil {
					return
				}
				closePair := func() { _ = client.Close(); _ = server.Close() }
				stop := context.AfterFunc(s.ctx, closePair)
				defer stop()
				defer closePair()
				handle(client, server, closePair)
			})
		}
	})
}

func newCommitProxy(t *testing.T, dsn string) (*commitProxy, string) {
	t.Helper()
	s := newProxyServer(t, dsn)
	p := &commitProxy{lost: make(chan struct{})}
	s.serve(func(client, server net.Conn, closePair func()) { p.forward(client, server, closePair) })
	return p, s.url
}

func (p *commitProxy) forward(client, server net.Conn, closePair func()) {
	// Только у первого пакета нет байта типа. Длина включает собственные
	// четыре байта, но не тип; TCP может разбить кадр на несколько чтений.
	startup, ok := readProxyFrame(client, false)
	if !ok {
		return
	}
	if _, err := server.Write(startup); err != nil {
		return
	}
	var waiting atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closePair()
		for {
			frame, ok := readProxyFrame(client, true)
			if !ok {
				return
			}
			if frame[0] == 'Q' && bytes.EqualFold(bytes.TrimSuffix(frame[5:], []byte{0}), []byte("commit")) &&
				p.armed.CompareAndSwap(true, false) {
				waiting.Store(true)
			}
			if _, err := server.Write(frame); err != nil {
				return
			}
		}
	}()
	defer func() { closePair(); <-done }()
	for {
		frame, ok := readProxyFrame(server, true)
		if !ok {
			return
		}
		if waiting.Load() && frame[0] == 'C' && bytes.Equal(frame[5:], []byte("COMMIT\x00")) {
			close(p.lost)
			return
		}
		if _, err := client.Write(frame); err != nil {
			return
		}
	}
}

func readProxyFrame(r io.Reader, typed bool) ([]byte, bool) {
	var hdr [5]byte
	n := 4
	if typed {
		n++
	}
	if _, err := io.ReadFull(r, hdr[:n]); err != nil {
		return nil, false
	}
	size := binary.BigEndian.Uint32(hdr[n-4 : n])
	if size < 4 || size > 1<<20 {
		return nil, false
	}
	frame := make([]byte, n+int(size)-4)
	copy(frame, hdr[:n])
	_, err := io.ReadFull(r, frame[n:])
	return frame, err == nil
}

func TestCommitLostReplyRemainsUncertain(t *testing.T) {
	dsn := freshPostgres(t)
	p, throughProxy := newCommitProxy(t, dsn)
	st := openStress(t, DriverPostgres, throughProxy, nil)
	first := seedCounter(t, st)
	reader := openStress(t, DriverPostgres, dsn, nil)
	ref := storestress.RandomRef(t)
	p.armed.Store(true)
	ids, commitErr := st.Commit(t.Context(), "portal", retryDrafts(ref)[:1])
	select {
	case <-p.lost:
	default:
		t.Fatal("прокси не перехватил CommandComplete для COMMIT")
	}
	got, err := reader.Since(t.Context(), "portal", []channel.Ref{ref}, first)
	require.NoErrorf(t, err, "независимое соединение должно видеть подтверждённую сервером запись")
	require.Lenf(t, got, 1, "повтор после потери ответа записал бы вторую копию")
	require.Equalf(t, "а", got[0].GetBody(), "на сервере записано тело партии")
	var counter uint64
	err = reader.db.QueryRowContext(t.Context(), "SELECT counter FROM counters WHERE tenant = 'portal'").Scan(&counter)
	require.NoErrorf(t, err, "счётчик арендатора должен читаться")
	require.Equalf(t, first.Counter()+1, counter, "потеря ответа не расходует второй mid")
	require.ErrorIsf(t, commitErr, push.ErrUncertain, "обрыв после COMMIT оставляет исход неизвестным")
	require.Nilf(t, ids, "без ответа COMMIT выдавать mid нельзя")
}
