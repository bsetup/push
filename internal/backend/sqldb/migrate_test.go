package sqldb

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
)

// Присутствие на файле SQLite мигрирует через драйвер sqlite и получает ту же
// копию файла перед миграцией существующей схемы, что и хранилище (ADR-0072),
// с записью в журнал драйвера присутствия. Настоящего второго шага у схемы
// присутствия нет, поэтому старую схему изображает текущая, а новую — она же с
// одной добавленной колонкой.
func TestSQLitePresenceMigrationIsCopied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presence.db")
	presence, err := NewPresence(t.Context(), PresenceOptions{DSN: path})
	require.NoErrorf(t, err, "присутствие обязано заводить схему в новом файле")
	ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
	require.NoErrorf(t, presence.Touch(t.Context(), "portal-a", []channel.Ref{ref}), "метка обязана записываться")
	require.NoErrorf(t, presence.Close(), "присутствие обязано закрываться")
	original := sqliteDialect.presenceSteps
	sqliteDialect.presenceSteps = append(slices.Clone(original), []string{
		`ALTER TABLE presence_marks ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
	})
	t.Cleanup(func() { sqliteDialect.presenceSteps = original })
	var logged bytes.Buffer

	presence, err = NewPresence(t.Context(), PresenceOptions{
		DSN:    path,
		Logger: slog.New(slog.NewTextHandler(&logged, nil)),
	})

	require.NoErrorf(t, err, "присутствие обязано мигрировать существующую схему")
	t.Cleanup(func() {
		assert.NoErrorf(t, presence.Close(), "присутствие обязано закрываться")
	})
	found, err := filepath.Glob(path + ".presence-v1-*.bak")
	require.NoErrorf(t, err, "поиск копий рядом с %s", path)
	require.Lenf(t, found, 1, "перед миграцией присутствия обязана сниматься ровно одна копия: %v", found)
	backup, err := sqlite.OpenReadOnly(t.Context(), found[0], sqlite.Pool{})
	require.NoErrorf(t, err, "копия %s обязана открываться как база", found[0])
	t.Cleanup(func() { assert.NoErrorf(t, backup.Close(), "копия обязана закрываться") })
	var marks int
	require.NoErrorf(t, backup.QueryRowContext(t.Context(), `SELECT count(*) FROM presence_marks`).Scan(&marks),
		"метки копии обязаны читаться")
	assert.NotZerof(t, marks, "в копии обязаны быть метки, записанные до миграции")
	require.NoErrorf(t, sqlite.CheckVersion(t.Context(), backup, componentPresence, original),
		"копия обязана нести схему присутствия до миграции")
	assert.Containsf(t, logged.String(), filepath.Base(found[0]),
		"копия обязана попасть в журнал драйвера присутствия: %s", &logged)
}
