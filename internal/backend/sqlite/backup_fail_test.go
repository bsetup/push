package sqlite

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Миграция, отказавшая до фиксации, откатывается целиком: файл базы тот же,
// что в копии, и копия этой попытки удаляется — иначе каждый перезапуск после
// отказа оставлял бы рядом с базой ещё одну её копию.
func TestFailedMigrationRemovesItsCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 1)
	broken := [][]string{notesSteps[0], {`THIS IS NOT SQL`}}
	var logged bytes.Buffer

	err := Migrate(t.Context(), db, notesComponent, broken, slog.New(slog.NewTextHandler(&logged, nil)))

	require.Errorf(t, err, "шаг с ошибкой обязан ронять миграцию")
	assert.Emptyf(t, copiesOf(t, path), "копия отказавшей миграции обязана удаляться")
	assert.Equalf(t, 1, schemaVersion(t, db), "отказавшая миграция обязана откатываться целиком")
	assert.Containsf(t, logged.String(), "копия базы удалена: миграция схемы не выполнена",
		"удаление копии обязано остаться в журнале: %s", &logged)
}

// Испорченную базу VACUUM INTO не копирует — он читает её целиком: отказ
// миграции, и рядом с базой не остаётся неполной копии.
func TestCorruptDatabaseRefusesMigrationWithoutCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	corruptNotesTable(t, path)
	db, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "испорченная база обязана открываться: заголовок и схема целы")
	t.Cleanup(func() { assert.NoErrorf(t, db.Close(), "база обязана закрываться") })

	err = Migrate(t.Context(), db, notesComponent, notesSteps, quiet)

	require.Errorf(t, err, "миграция испорченной базы обязана отказывать")
	assert.Containsf(t, err.Error(), "копия базы перед миграцией схемы notes не снята",
		"отказ обязан называть копию: %v", err)
	assert.Emptyf(t, copiesOf(t, path), "неполная копия обязана удаляться")
	assert.Equalf(t, 1, schemaVersion(t, db), "схема без копии обязана остаться прежней версии")
}

// corruptNotesTable заводит схему заметок первой версии и забивает корневую
// страницу таблицы notes байтами 0xFF. База закрывается до порчи: журнал WAL
// переносится в файл, и страница лежит в нём, а не в -wal.
func corruptNotesTable(t *testing.T, path string) {
	t.Helper()
	db, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "база %s обязана открываться", path)
	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps[:1], quiet),
		"схема первой версии обязана заводиться")
	for i := range 20 {
		_, err = db.ExecContext(t.Context(), `INSERT INTO notes (id, body) VALUES (?, ?)`, i, fmt.Sprintf("заметка %d", i))
		require.NoErrorf(t, err, "заметка %d обязана записываться", i)
	}
	var root, pageSize int64
	require.NoErrorf(t, db.QueryRowContext(t.Context(),
		`SELECT rootpage FROM sqlite_master WHERE name = 'notes'`).Scan(&root), "страница таблицы обязана читаться")
	require.NoErrorf(t, db.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&pageSize),
		"размер страницы обязан читаться")
	require.NoErrorf(t, db.Close(), "база обязана закрываться")

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoErrorf(t, err, "файл базы обязан открываться на запись")
	_, err = f.WriteAt(bytes.Repeat([]byte{0xFF}, int(pageSize)), (root-1)*pageSize)
	require.NoErrorf(t, err, "страница таблицы обязана перезаписываться")
	require.NoErrorf(t, f.Close(), "файл базы обязан закрываться")
}

// Копия несёт те же данные, что и база, и читается не шире её.
func TestCopyIsNoWiderThanDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 1)
	narrowed := os.Chmod(path, 0o640) //nolint:gosec // G302: права проверяемого файла базы
	require.NoErrorf(t, narrowed, "права базы обязаны меняться")

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps, quiet),
		"миграция существующей схемы обязана пройти")

	found := copiesOf(t, path)
	require.Lenf(t, found, 1, "перед миграцией обязана сниматься ровно одна копия: %v", found)
	info, err := os.Stat(found[0])
	require.NoErrorf(t, err, "копия %s обязана читаться", found[0])
	assert.Equalf(t, os.FileMode(0o640), info.Mode().Perm(),
		"копия обязана получать права базы (umask теста не уже 027): %v", info.Mode())
}

// Хранилище пишет о копии в свой журнал: логгер из Options доходит до
// миграции. Второго шага у схемы хранилища нет, поэтому старую схему
// изображает текущая, а новую — она же с одной добавленной колонкой.
func TestStoreMigrationCopyGoesToStoreLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "хранилище обязано заводить схему в новом файле")
	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")
	original := storeSteps
	storeSteps = append(slices.Clone(original), []string{`ALTER TABLE counters ADD COLUMN note TEXT NOT NULL DEFAULT ''`})
	t.Cleanup(func() { storeSteps = original })
	var logged bytes.Buffer

	st, err = NewStore(t.Context(), path, Options{Logger: slog.New(slog.NewTextHandler(&logged, nil))})

	require.NoErrorf(t, err, "хранилище обязано мигрировать существующую схему")
	t.Cleanup(func() { assert.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
	assert.Containsf(t, logged.String(), "копия базы снята перед миграцией схемы",
		"копия обязана попасть в журнал хранилища: %s", &logged)
	assert.Containsf(t, logged.String(), "component=store", "запись обязана называть компонент: %s", &logged)
	assert.Lenf(t, copiesOf(t, path), 1, "перед миграцией хранилища обязана сниматься копия")
}
