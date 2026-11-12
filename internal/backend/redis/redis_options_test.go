package redis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Срок чтения и записи соединения не короче op_timeout: go-redis по умолчанию
// ставит пять секунд, и при op_timeout длиннее них ответ скрипта партии,
// который go-redis не повторяет (ADR-0059), обрывался бы на пяти секундах —
// исход unknown, хотя срок операции не вышел. Короче пяти секунд срок
// операции режет сам контекст, и умолчание библиотеки остаётся. Срок из
// адреса — выбор эксплуатанта, и он не меняется.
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
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, err := newClient(c.dsn, newPool(c.opTimeout, 0))
			require.NoErrorf(t, err, "адрес %q обязан разбираться", c.dsn)
			t.Cleanup(func() { _ = client.Close() })

			opt := client.Options()
			assert.Equalf(t, c.want, opt.ReadTimeout, "срок чтения при op_timeout %s и адресе %q", c.opTimeout, c.dsn)
			assert.Equalf(t, c.want, opt.WriteTimeout, "срок записи при op_timeout %s и адресе %q", c.opTimeout, c.dsn)
		})
	}
}
