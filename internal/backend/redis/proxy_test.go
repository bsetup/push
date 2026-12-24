//go:build backends

package redis

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Redis общий для прогона, поэтому связь рвёт посредник.
type proxy struct {
	target string
	ln     net.Listener
	db     int

	mu     sync.Mutex
	broken bool
	conns  []net.Conn

	// frozen задерживает пересылку, не закрывая TCP.
	frozen   sync.RWMutex
	isFrozen bool

	accepted atomic.Int64

	// Заморозка до пересылки первой записи якоря шины.
	freezeOnAnchor atomic.Bool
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
		p.Thaw()
		p.Break()
	})
	return p
}

func (p *proxy) Freeze() {
	p.frozen.Lock()
	p.mu.Lock()
	p.isFrozen = true
	p.mu.Unlock()
}

func (p *proxy) Thaw() {
	p.mu.Lock()
	was := p.isFrozen
	p.isFrozen = false
	p.mu.Unlock()
	if was {
		p.frozen.Unlock()
	}
}

func (p *proxy) dsn() string {
	return fmt.Sprintf("redis://%s/%d", p.ln.Addr().String(), p.db)
}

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
		p.accepted.Add(1)
		upstream, err := p.connect(client)
		if err != nil {
			_ = client.Close()
			continue
		}
		go p.pipe(client, upstream)
		go p.pipe(upstream, client)
	}
}

func (p *proxy) connect(client net.Conn) (net.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken {
		return nil, errors.New("посредник в разрыве")
	}
	upstream, err := net.Dial("tcp", p.target)
	if err != nil {
		return nil, err
	}
	p.conns = append(p.conns, client, upstream)
	return upstream, nil
}

func (p *proxy) pipe(dst, src net.Conn) {
	defer func() { _ = dst.Close() }()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if p.freezeOnAnchor.Load() && bytes.Contains(buf[:n], []byte(fieldAnchor)) &&
				p.freezeOnAnchor.CompareAndSwap(true, false) {
				p.Freeze()
			}
			p.frozen.RLock()
			_, werr := dst.Write(buf[:n])
			p.frozen.RUnlock()
			if werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
