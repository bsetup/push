//go:build backends

package redis

import (
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Скрипт партии исполнился, а ответ потерян вместе со связью, и Redis сразу
// пропал: ответ на подключение — отказ. Такая партия записана, и исход её
// для ядра обязан быть неизвестным: определённый отказ ядро повторяет по
// одному (ADR-0040), и в истории оказалась бы копия с новыми mid. go-redis,
// повторив команду, вернул бы ошибку последней попытки — отказ подключения,
// «команда не уходила», — поэтому скрипт партии идёт одной попыткой
// (ADR-0059). Тест стережёт и сам контракт библиотеки: версия go-redis, у
// которой отключение повтора на уровне команды перестанет работать, вернёт
// здесь отказ подключения вместо ErrUncertain.
//
// Отказ подключения, когда команда не уходила вовсе, остаётся определённым.
func TestCommitWithLostReplyIsUncertain(t *testing.T) {
	cut := newReplyCutter(t, requireDSN(t))
	st := openStress(t, StoreOptions{DSN: cut.dsn()})
	raw := rawClient(t)
	ref := commitRef(t, "aa000000000000000000000000000001")

	cut.armed.Store(true)
	_, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("один", ref), commitDraft("два", ref)})

	require.Errorf(t, err, "партия с потерянным ответом обязана отказать")
	n, hgetErr := raw.HGet(t.Context(), st.counterKey("portal"), "n").Result()
	require.NoErrorf(t, hgetErr, "партия обязана дойти до Redis: счётчик арендатора не заведён")
	require.Equalf(t, "2", n, "скрипт партии обязан исполниться до обрыва")
	require.ErrorIsf(t, err, push.ErrUncertain,
		"записанная партия с потерянным ответом — неизвестный исход, а не отказ последней попытки: %v", err)

	_, err = st.Commit(t.Context(), "portal", []push.Draft{commitDraft("три", ref)})
	require.Errorf(t, err, "партия при закрытом порте обязана отказать")
	assert.NotErrorIsf(t, err, push.ErrUncertain, "отказ подключения — команда не уходила, исход определённый: %v", err)
}

// replyCutter — посредник до Redis, который по сигналу рвёт связь на первом
// ответе-массиве — ответе скрипта партии; отказы (NOSCRIPT) он пропускает — и
// закрывает слушатель: новое подключение получает отказ.
type replyCutter struct {
	ln     net.Listener
	target string
	db     int
	armed  atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
	once  sync.Once
}

func newReplyCutter(t *testing.T, dsn string) *replyCutter {
	t.Helper()
	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "посредник обязан открывать слушатель")
	c := &replyCutter{ln: ln, target: opt.Addr, db: opt.DB}
	go c.serve()
	t.Cleanup(c.cut)
	return c
}

func (c *replyCutter) dsn() string {
	return "redis://" + c.ln.Addr().String() + "/" + strconv.Itoa(c.db)
}

// cut закрывает слушатель и все соединения.
func (c *replyCutter) cut() {
	c.once.Do(func() {
		_ = c.ln.Close()
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, conn := range c.conns {
			_ = conn.Close()
		}
	})
}

func (c *replyCutter) serve() {
	for {
		client, err := c.ln.Accept()
		if err != nil {
			return
		}
		upstream, err := net.Dial("tcp", c.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		c.mu.Lock()
		c.conns = append(c.conns, client, upstream)
		c.mu.Unlock()
		go c.forward(upstream, client, false)
		go c.forward(client, upstream, true)
	}
}

// forward пересылает куски; ответы сервера (replies) под сигналом проверяются
// на ответ-массив.
func (c *replyCutter) forward(dst, src net.Conn, replies bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if replies && c.armed.Load() && buf[0] == '*' {
				c.cut()
				return
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
