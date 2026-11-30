//go:build backends

package sqldb

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stallProxy глушит запрос версии схемы: startup, аутентификация и Ping идут
// насквозь, а кадр с текстом запроса к schema_version теряется — так ведёт
// себя PostgreSQL, замолчавший после удачного Ping.
type stallProxy struct {
	armed   atomic.Bool
	stalled chan struct{}
}

func newStallProxy(t *testing.T, dsn string) (*stallProxy, string) {
	t.Helper()
	s := newProxyServer(t, dsn)
	p := &stallProxy{stalled: make(chan struct{})}
	s.serve(func(client, server net.Conn, closePair func()) { p.forward(client, server, closePair) })
	return p, s.url
}

func (p *stallProxy) forward(client, server net.Conn, closePair func()) {
	// Только у первого пакета нет байта типа (см. commitProxy.forward).
	startup, ok := readProxyFrame(client, false)
	if !ok {
		return
	}
	if _, err := server.Write(startup); err != nil {
		return
	}
	var hold atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closePair()
		for {
			frame, ok := readProxyFrame(client, true)
			if !ok {
				return
			}
			// Запрос версии схемы теряется целиком: Parse уходит в никуда, и
			// ответа на него не будет никогда; остальное идёт как обычно.
			if bytes.Contains(frame, []byte("schema_version")) && p.armed.CompareAndSwap(true, false) {
				hold.Store(true)
				close(p.stalled)
				continue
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
		// После перехвата ответы читаются и выбрасываются: соединение живо,
		// ответ не приходит — клиент и ждёт сверку схемы вечно.
		if !hold.Load() {
			if _, err := client.Write(frame); err != nil {
				return
			}
		}
	}
}

// Сверка схемы на чтение ограничена сроком операции (правило «у каждого
// внешнего вызова — срок», docs/go-skills.md): inspect открывает базу с
// context.Background, и PostgreSQL, замолчавший на запросе версии после
// удачного Ping, держал бы его вечно. Конструктор обязан вернуться за
// op_timeout с запасом; на невыправленном коде горутина-клиент виснет, тест
// умирает по сторожу, а уборка прокси рвёт зависшее соединение.
func TestReadOnlySchemaCheckBoundedByOpTimeout(t *testing.T) {
	const opTimeout = time.Second
	dsn := freshPostgres(t)
	p, proxied := newStallProxy(t, dsn)
	p.armed.Store(true)

	done := make(chan error, 1)
	go func() {
		_, err := NewPresence(context.Background(), PresenceOptions{
			DSN:       proxied,
			ReadOnly:  true,
			OpTimeout: opTimeout,
		})
		done <- err
	}()

	select {
	case <-p.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("прокси не перехватил запрос версии схемы: тест не дошёл до зависшего ответа")
	}
	select {
	case err := <-done:
		require.Errorf(t, err, "сверка схемы после зависшего ответа обязана отказать, а не висеть")
	case <-time.After(opTimeout + 5*time.Second):
		t.Fatal("NewPresence не вернулся за op_timeout: сверка схемы на чтение не ограничена сроком операции")
	}
}
