package redis

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Политику вытеснения спрашивает каждое новое соединение хранилища и обоих
// клиентов шины — у одного узла и за Sentinel (ADR-0081): проверка висит на
// OnConnect клиента go-redis, у Redis Cluster — у клиента каждого узла.
// Присутствию политика безразлична, и его соединения её не спрашивают.
// Сервер не нужен: клиенты собираются без связи.
func TestDriversAskPolicyOnEveryNewConnection(t *testing.T) {
	for _, dsn := range []string{
		"redis://127.0.0.1:1/0", "redis+sentinel://127.0.0.1:1/0?master_name=m", "redis+cluster://127.0.0.1:1",
	} {
		t.Run(dsn, func(t *testing.T) {
			logs := newLogBuffer()
			st, err := NewStore(t.Context(), StoreOptions{DSN: dsn, OpTimeout: 200 * time.Millisecond,
				Logger: logs.logger()})
			require.NoErrorf(t, err, "недоступный Redis хранилищу не отказ")
			t.Cleanup(func() { _ = st.Close() })
			b, err := NewBus(BusOptions{DSN: dsn, Logger: logs.logger()})
			require.NoErrorf(t, err, "шина собирается без связи")
			t.Cleanup(func() { _ = b.Close() })
			reader, err := b.newReader()
			require.NoErrorf(t, err, "клиент чтения шины собирается без связи")
			t.Cleanup(func() { _ = reader.Close() })
			p, err := NewPresence(PresenceOptions{DSN: dsn})
			require.NoErrorf(t, err, "присутствие собирается без связи")
			t.Cleanup(func() { _ = p.Close() })

			assert.Truef(t, viewOf(st.client).onConnect, "соединения хранилища спрашивают политику")
			assert.Truef(t, viewOf(b.client).onConnect, "соединения публикации шины спрашивают политику")
			assert.Truef(t, viewOf(reader).onConnect, "соединение чтения шины спрашивает политику")
			assert.Falsef(t, viewOf(p.client).onConnect, "присутствию политика безразлична")
		})
	}
}

// Первая связь при сборке хранилища: политика allkeys-* — отказ сборки
// (ADR-0035), недоступность — запись в журнал, а не отказ.
func TestStoreStartRefusesOnlyEvictingPolicy(t *testing.T) {
	logs := newLogBuffer()
	s := &Store{log: logs.logger()}

	require.NoErrorf(t, s.started(nil), "связь есть, политика годна")
	refusal := evictingPolicyError{"allkeys-lru"}
	require.ErrorIsf(t, s.started(refusal), errEvictingPolicy, "allkeys-* при старте — отказ сборки")
	require.NoErrorf(t, s.started(io.EOF), "недоступный Redis — не отказ")
	assert.Truef(t, logs.hasPrefix("хранилище недоступно при старте"), "недоступность пишется в журнал")
	assert.Equalf(t, 1, logs.total(), "запись одна — о недоступности, не об отказе политики")
}
