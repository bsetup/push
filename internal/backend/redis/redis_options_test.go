package redis

import (
	"fmt"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Срок чтения и записи соединения не короче op_timeout и умолчания go-redis
// (defaultReadTimeout): ответ скрипта партии, который go-redis не повторяет
// (ADR-0059), не обрывается раньше срока операции, иначе исход партии
// неизвестен (см. newClient). Срок read_timeout из адреса — выбор эксплуатанта
// и не меняется.
func TestConnectionTimeoutsCoverOpTimeout(t *testing.T) {
	cases := []struct {
		name      string
		dsn       string
		opTimeout time.Duration
		want      time.Duration
	}{
		{"op_timeout длиннее умолчания", "redis://127.0.0.1:1/0", 12 * time.Second, 12 * time.Second},
		{"op_timeout короче умолчания", "redis://127.0.0.1:1/0", 2 * time.Second, 5 * time.Second},
		{"read_timeout из адреса", "redis://127.0.0.1:1/0?read_timeout=3s", 12 * time.Second, 3 * time.Second},
		{"Sentinel, op_timeout длиннее умолчания", "redis+sentinel://127.0.0.1:1/0?master_name=m", 12 * time.Second,
			12 * time.Second},
		{"Sentinel, read_timeout из адреса", "redis+sentinel://127.0.0.1:1/0?master_name=m&read_timeout=3s",
			12 * time.Second, 3 * time.Second},
		{"Cluster, op_timeout длиннее умолчания", "redis+cluster://127.0.0.1:1", 12 * time.Second, 12 * time.Second},
		{"Cluster, read_timeout из адреса", "redis+cluster://127.0.0.1:1?read_timeout=3s", 12 * time.Second,
			3 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, err := newClient(c.dsn, newPool(c.opTimeout, 0), nil)
			require.NoErrorf(t, err, "адрес %q обязан разбираться", c.dsn)
			t.Cleanup(func() { _ = client.Close() })

			opt := viewOf(client)
			assert.Equalf(t, c.want, opt.read, "срок чтения при op_timeout %s и адресе %q", c.opTimeout, c.dsn)
			assert.Equalf(t, c.want, opt.write, "срок записи при op_timeout %s и адресе %q", c.opTimeout, c.dsn)
			assert.Equalf(t, defaultMaxOpenConns, opt.pool, "размер пула — max_open_conns, адрес %q", c.dsn)
		})
	}
}

// clientView — то, что тесты смотрят у клиента любого вида: у одного узла и
// Sentinel — Options, у Redis Cluster — ClusterOptions.
type clientView struct {
	read, write time.Duration
	pool        int
	onConnect   bool
}

func viewOf(c goredis.UniversalClient) clientView {
	switch c := c.(type) {
	case *goredis.Client:
		o := c.Options()
		return clientView{read: o.ReadTimeout, write: o.WriteTimeout, pool: o.PoolSize, onConnect: o.OnConnect != nil}
	case *goredis.ClusterClient:
		o := c.Options()
		return clientView{read: o.ReadTimeout, write: o.WriteTimeout, pool: o.PoolSize, onConnect: o.OnConnect != nil}
	}
	panic(fmt.Sprintf("клиент неизвестного вида %T", c))
}
