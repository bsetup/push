package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Отказ хранилища называет арендатора, но не канал: ядро пишет текст отказа в
// журнал на уровне error, а знание идентификатора приватного канала равно
// праву читать канал (см. channel/parse.go; тот же тест у sqldb —
// TestReadRefusalsDoNotNameChannel).
func TestRefusalsDoNotNameChannel(t *testing.T) {
	private := mustChannelID(t, "aa0000000000000000000000000000a1")
	public := mustChannelID(t, "bb0000000000000000000000000000b2")
	rcpt := []channel.Ref{{Private: private, Public: public, HasPublic: true}}
	assertNoChannel := func(t *testing.T, err error) {
		t.Helper()
		for _, id := range []channel.ID{private, public} {
			assert.NotContainsf(t, err.Error(), id.Hex(), "отказ не называет идентификатор канала: %v", err)
		}
	}

	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, fixedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	t.Run("чтение", func(t *testing.T) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		_, sinceErr := st.Since(canceled, testTenant, rcpt, protocol.MessageID{})
		_, lastErr := st.LastID(canceled, testTenant, rcpt)

		for op, err := range map[string]error{"Since": sinceErr, "LastID": lastErr} {
			require.Errorf(t, err, "%s: отменённый контекст обязан давать отказ", op)
			require.ErrorIsf(t, err, context.Canceled, "%s: причина отказа сохраняется: %v", op, err)
			assert.Containsf(t, err.Error(), `"`+testTenant+`"`, "%s: отказ называет арендатора: %v", op, err)
			assertNoChannel(t, err)
		}
	})

	t.Run("запись ссылки партии", func(t *testing.T) {
		// Отказ вставки ссылки задан триггером на отдельном пуле той же базы:
		// канал, названный получателем, до ссылки доходит, а сама вставка
		// отказывает — так же, как отказал бы полный диск.
		db, err := Open(t.Context(), path, Pool{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		_, err = db.ExecContext(t.Context(), `CREATE TRIGGER refuse_refs BEFORE INSERT ON channel_index
			BEGIN SELECT RAISE(ABORT, 'вставка ссылки отказана'); END`)
		require.NoErrorf(t, err, "подготовка отказа вставки ссылки обязана пройти")

		_, err = st.Commit(t.Context(), testTenant, []push.Draft{draft("m", rcpt...)})

		require.Errorf(t, err, "отказ вставки ссылки обязан отказать партию")
		require.ErrorContainsf(t, err, "вставка ссылки отказана", "причина отказа сохраняется: %v", err)
		assert.Containsf(t, err.Error(), `"`+testTenant+`"`, "отказ называет арендатора: %v", err)
		assertNoChannel(t, err)
	})
}
