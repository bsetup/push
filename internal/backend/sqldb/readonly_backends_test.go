//go:build backends

package sqldb

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
)

// Подключение на чтение (inspect, ADR-0041) на живой СУБД схему не заводит:
// пустая база — отказ «схема не заведена», и таблиц после него в ней нет.
// Схему, заведённую процессом serve, оно читает.
func TestReadOnlyDoesNotMigrateLiveDatabase(t *testing.T) {
	for name, fresh := range liveDialects() {
		t.Run(name, func(t *testing.T) {
			dsn := fresh(t)

			_, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn, ReadOnly: true})
			require.Errorf(t, err, "присутствие на чтение на пустой базе обязано отказывать")
			assert.Containsf(t, err.Error(), "схема presence", "отказ обязан называть причину: %v", err)
			_, err = NewStore(t.Context(), StoreOptions{Driver: name, DSN: dsn, ReadOnly: true})
			require.Errorf(t, err, "хранилище на чтение на пустой базе обязано отказывать")
			db, err := Open(t.Context(), name, dsn, Pool{ReadOnly: true})
			require.NoError(t, err)
			require.Errorf(t, CheckTenantSchema(t.Context(), db), "таблица арендаторов на чтение не заводится")
			require.NoError(t, db.Close())
			assert.Zerof(t, tableCount(t, name, dsn), "подключение на чтение не создаёт ни одной таблицы")

			// Схема старше программы — тоже отказ: мигрирует её serve.
			execOn(t, name, dsn, `CREATE TABLE schema_version (component VARCHAR(32) PRIMARY KEY, version INT NOT NULL)`)
			execOn(t, name, dsn, `INSERT INTO schema_version (component, version) VALUES ('presence', 0)`)
			_, err = NewPresence(t.Context(), PresenceOptions{DSN: dsn, ReadOnly: true})
			require.Errorf(t, err, "схема старше программы на чтение не мигрирует")
			assert.Containsf(t, err.Error(), "версии 0", "отказ обязан называть версию: %v", err)

			server, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn})
			require.NoError(t, err)
			ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
			require.NoError(t, server.Touch(t.Context(), "portal-a", []channel.Ref{ref}))
			require.NoError(t, server.Close())
			reader, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn, ReadOnly: true})
			require.NoErrorf(t, err, "заведённая сервером схема открывается на чтение")
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			online, err := reader.Online(t.Context(), "portal-a", []channel.Ref{ref})
			require.NoError(t, err)
			assert.Equalf(t, []bool{true}, online, "метка сервера видна")
		})
	}
}

// tableCount — число таблиц в базе (MySQL) или схеме (PostgreSQL) теста.
func tableCount(t *testing.T, dialect, dsn string) int {
	t.Helper()
	driver, query := "mysql", `SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE()`
	if dialect == DriverPostgres {
		driver, query = "pgx", `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema()`
	}
	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&n))
	return n
}

// execOn исполняет выражение в базе (MySQL) или схеме (PostgreSQL) теста.
func execOn(t *testing.T, dialect, dsn, stmt string) {
	t.Helper()
	driver := "mysql"
	if dialect == DriverPostgres {
		driver = "pgx"
	}
	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), stmt)
	require.NoErrorf(t, err, "выражение теста: %s", stmt)
}
