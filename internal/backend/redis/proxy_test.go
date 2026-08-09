//go:build backends

package redis

import (
	"fmt"
	"io"
	"net"
	"sync"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// proxy — обрыв сети между процессом и Redis без testcontainers и без прав
// root: посредник в том же процессе, который умеет разрывать связь и
// восстанавливать её. Иначе сценарий деградации шины (docs/architecture.md §9)
// не проверить вовсе — сам Redis остановить нельзя, он общий на весь прогон.
//
// Разрыв воспроизводится как исчезнувший маршрут, а не как отказ сервера:
// открытые соединения закрываются, новые принимаются и тут же закрываются.
type proxy struct {
	target string
	ln     net.Listener
	db     int

	mu     sync.Mutex
	broken bool
	conns  []net.Conn
}

func newProxy(t *testing.T, dsn string) *proxy {
	t.Helper()
	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "посредник обязан открывать слушатель")

	p := &proxy{target: opt.Addr, ln: ln, db: opt.DB}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.Break()
	})
	return p
}

// dsn — адрес, который видит драйвер вместо настоящего Redis.
func (p *proxy) dsn() string {
	return fmt.Sprintf("redis://%s/%d", p.ln.Addr().String(), p.db)
}

// Break рвёт связь: открытые соединения закрываются, новые не обслуживаются.
func (p *proxy) Break() {
	p.mu.Lock()
	p.broken = true
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

// Repair возвращает связь: следующая попытка подключения проходит насквозь.
func (p *proxy) Repair() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.broken = false
}

func (p *proxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		upstream, err := p.connect(client)
		if err != nil {
			_ = client.Close()
			continue
		}
		go pipe(client, upstream)
		go pipe(upstream, client)
	}
}

// connect открывает связь до Redis, если она сейчас разрешена, и берёт обе
// стороны на учёт: разрыв обязан закрыть именно их.
func (p *proxy) connect(client net.Conn) (net.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken {
		return nil, fmt.Errorf("посредник в разрыве")
	}
	upstream, err := net.Dial("tcp", p.target)
	if err != nil {
		return nil, err
	}
	p.conns = append(p.conns, client, upstream)
	return upstream, nil
}

func pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
}
