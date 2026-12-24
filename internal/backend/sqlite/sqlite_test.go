package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

const (
	testTenant  = "portal-a"
	testChannel = "aa000000000000000000000000000001"
)

var testClock = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

func fixedOptions() Options {
	return Options{Now: func() time.Time { return testClock }}
}

func TestStoreKeepsHistoryAndCounterAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	ref := channel.Ref{Private: mustChannelID(t, testChannel)}

	before, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "первое открытие базы обязано пройти")
	_, err = before.Commit(t.Context(), testTenant, []push.Draft{draft("до перезапуска", ref)})
	require.NoError(t, err)
	require.NoErrorf(t, before.Close(), "закрытие базы обязано пройти")

	after, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "повторное открытие существующей базы обязано пройти — схема идемпотентна")
	t.Cleanup(func() { require.NoError(t, after.Close()) })

	next, err := after.Commit(t.Context(), testTenant, []push.Draft{draft("после")})
	require.NoError(t, err)
	assert.Equalf(t, uint64(2), next[0].Counter(),
		"счётчик обязан продолжиться после перезапуска, а не начаться заново: выдано %s", next[0])

	got, err := after.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	require.Lenf(t, got, 1, "история обязана пережить перезапуск процесса")
	assert.Equalf(t, "до перезапуска", got[0].GetBody(), "тело сообщения обязано вернуться дословно")
}

// Предел слишком велик, чтобы достичь его публикациями.
func TestCommitRefusesExhaustedTenantCounter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, fixedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	db, err := Open(t.Context(), path, Pool{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO counters (tenant, last_sec, counter) VALUES (?, ?, ?)`,
		testTenant, testClock.Unix(), 9999999999999998)
	require.NoErrorf(t, err, "подготовка счётчика у предела обязана пройти")

	one := []push.Draft{draft("m")}
	_, err = st.Commit(t.Context(), testTenant, append(one, one...))
	require.Errorf(t, err, "партия, не помещающаяся в остаток счётчика, обязана отказать")
	last, err := st.Commit(t.Context(), testTenant, one)
	require.NoErrorf(t, err, "последнее представимое значение счётчика обязано выдаваться")
	assert.Equalf(t, uint64(9999999999999999), last[0].Counter(), "предельное значение счётчика — шестнадцать девяток")

	_, err = st.Commit(t.Context(), testTenant, one)
	require.Errorf(t, err, "за пределом шестнадцати цифр обязан быть явный отказ, а не испорченный mid")
	require.ErrorContainsf(t, err, "10000000000000000",
		"отказ обязан называть вышедшее за разряд значение, иначе причину не найти: %v", err)
	assert.ErrorContainsf(t, err, testTenant, "отказ обязан называть арендатора: %v", err)
}

func TestOpenCreatesDirectoryForDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "var", "lib", "store.db")

	st, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "открытие базы в несуществующем каталоге обязано создать каталог")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	assert.FileExistsf(t, path, "файл базы обязан появиться по указанному пути")
}

func TestOpenRejectsEmptyDSN(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	_, err := Open(t.Context(), "   ", Pool{})
	require.Errorf(t, err, "без пути к файлу драйверу нечего открывать")
	require.ErrorContainsf(t, err, "путь к файлу", "отказ обязан объяснять, чего не хватает: %v", err)

	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "рабочий каталог теста читается")
	assert.Emptyf(t, entries, "отказ не оставляет в рабочем каталоге ни файла базы, ни журнала: %v", entries)
}

func TestWithDefaultsKeepsOperatorParameters(t *testing.T) {
	params, err := withDefaults("", Pool{}.withDefaults())
	require.NoError(t, err)
	for _, want := range []string{"busy_timeout%285000%29", "journal_mode%28WAL%29", "_txlock=immediate"} {
		assert.Containsf(t, params, want, "умолчание %q обязано попасть в строку подключения: %s", want, params)
	}

	params, err = withDefaults("_pragma=journal_mode(DELETE)&_txlock=exclusive", Pool{}.withDefaults())
	require.NoError(t, err)
	assert.Containsf(t, params, "journal_mode%28DELETE%29", "выбор оператора обязан остаться: %s", params)
	assert.NotContainsf(t, params, "journal_mode%28WAL%29", "умолчание не должно дублировать заданное: %s", params)
	assert.Containsf(t, params, "_txlock=exclusive", "выбор оператора обязан остаться: %s", params)
}

func mustChannelID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoError(t, err)
	return id
}

func draft(body string, rcpt ...channel.Ref) push.Draft {
	return push.Draft{Message: &pb.OutgoingMessage{Body: body, Expiry: 3600}, Rcpt: rcpt}
}

func TestForeignWriteLockFailsWithinOpTimeout(t *testing.T) {
	const opTimeout = 300 * time.Millisecond
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, Options{OpTimeout: opTimeout})
	require.NoErrorf(t, err, "хранилище обязано открываться")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	other, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "второе подключение к файлу обязано открываться")
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	tx, err := other.BeginTx(t.Context(), nil)
	require.NoErrorf(t, err, "чужая транзакция записи обязана начинаться")
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `INSERT INTO counters (tenant, last_sec, counter) VALUES ('чужой', 1, 1)`)
	require.NoErrorf(t, err, "чужая запись обязана брать блокировку файла")

	start := time.Now()
	_, err = st.Commit(context.Background(), testTenant, []push.Draft{draft("m")})
	elapsed := time.Since(start)

	require.Errorf(t, err, "партия при чужой блокировке файла обязана отказывать по сроку")
	assert.Lessf(t, elapsed, opTimeout+time.Second,
		"отказ обязан прийти за op_timeout = %s, а не за пять секунд busy_timeout: пришёл за %s", opTimeout, elapsed)
}

func TestStorePoolIsBounded(t *testing.T) {
	for want, set := range map[int]int{4: 4, 32: 0} {
		st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{MaxOpenConns: set})
		require.NoErrorf(t, err, "хранилище обязано открываться")
		got := st.db.Stats().MaxOpenConnections
		require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")
		assert.Equalf(t, want, got, "max_open_conns = %d обязан давать предел пула %d", set, want)
	}
}

func TestJournalSizeIsLimitedByDefault(t *testing.T) {
	for dsn, want := range map[string]int64{
		"store.db": 64 << 20,
		"store.db?_pragma=journal_size_limit(1000)": 1000,
	} {
		db, err := Open(t.Context(), filepath.Join(t.TempDir(), dsn), Pool{})
		require.NoErrorf(t, err, "база %q обязана открываться", dsn)
		var got int64
		require.NoErrorf(t, db.QueryRowContext(t.Context(), `PRAGMA journal_size_limit`).Scan(&got),
			"journal_size_limit обязан читаться")
		require.NoError(t, db.Close())
		assert.Equalf(t, want, got, "journal_size_limit у %q", dsn)
	}
}

func TestQuickCheckFlagRejectsUnknownValue(t *testing.T) {
	_, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db")+"?_quick_check=maybe", Options{})

	require.Errorf(t, err, "неизвестное значение _quick_check обязано отвергаться")
	assert.ErrorContainsf(t, err, "_quick_check", "отказ обязан называть параметр: %v", err)
}
