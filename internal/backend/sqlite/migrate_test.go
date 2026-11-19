package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Схема, заведённая более новой версией программы, даёт отказ при старте
// (ADR-0034): работать поверх таблиц, которых программа не знает, нельзя.
func TestNewerSchemaIsRefusedAtStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база обязана заводиться")
	_, err = st.db.ExecContext(t.Context(), `UPDATE schema_version SET version = 99 WHERE component = 'store'`)
	require.NoErrorf(t, err, "версия схемы обязана записываться")
	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")

	st, err = NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "схема новее программы обязана отвергаться при старте")
	assert.ErrorIsf(t, err, ErrSchemaNewer, "отказ обязан называться схемой новее программы: %v", err)
}

// Шаги миграции, уже записанные в schema_version, не исполняются снова: версия
// — число применённых шагов (ADR-0034). Видно это по таблице, убранной руками:
// при совпавшей версии её никто не заводит заново. Что совпавшая версия не
// требует и прав на DDL, проверяют MySQL и PostgreSQL
// (sqldb.TestStoreStartsWithDMLOnlyUserOnMigratedSchema): у файла SQLite права
// на DDL отдельно от записи нет.
func TestRecordedStepsAreNotReapplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база обязана заводиться")
	_, err = st.db.ExecContext(t.Context(), `DROP TABLE channel_index`)
	require.NoErrorf(t, err, "таблица обязана убираться")
	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")

	st, err = NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база с совпавшей версией обязана открываться")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	var n int
	require.NoError(t, st.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'channel_index'`).Scan(&n))
	assert.Zerof(t, n, "при совпавшей версии схемы DDL не исполняется: убранная таблица не появилась снова")
}

// Версия записывается миграцией: следующий старт обязан видеть её и идти
// быстрым путём.
func TestMigrationRecordsSchemaVersion(t *testing.T) {
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{})
	require.NoErrorf(t, err, "база обязана заводиться")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	var v int
	require.NoErrorf(t, st.db.QueryRowContext(t.Context(),
		`SELECT version FROM schema_version WHERE component = 'store'`).Scan(&v), "версия схемы обязана читаться")
	assert.Equalf(t, len(storeSteps), v, "миграция обязана записать номер последнего шага")
}
