package sqlite

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Копия файла базы перед миграцией схемы (ADR-0072). У компонентов один шаг
// схемы, потому что до тега 1.0.0 правки DDL идут в первый шаг (ADR-0034), и
// миграции существующей схемы нет. Копию поэтому проверяет синтетическая схема
// из двух шагов: таблица заметок и колонка, добавленная к ней вторым шагом.

const notesComponent = "notes"

var notesSteps = [][]string{
	{`CREATE TABLE notes (id INTEGER NOT NULL PRIMARY KEY, body TEXT NOT NULL) STRICT`},
	{`ALTER TABLE notes ADD COLUMN author TEXT NOT NULL DEFAULT ''`},
}

var quiet = slog.New(slog.DiscardHandler)

// notesAtFirstVersion заводит в файле path схему заметок первой версии с rows
// строками — существующую базу, которую следующая версия программы мигрирует.
func notesAtFirstVersion(t *testing.T, path string, rows int) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "база %s обязана открываться", path)
	t.Cleanup(func() { assert.NoErrorf(t, db.Close(), "база обязана закрываться") })
	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps[:1], quiet),
		"схема первой версии обязана заводиться")
	for i := range rows {
		_, err := db.ExecContext(t.Context(), `INSERT INTO notes (id, body) VALUES (?, ?)`, i, fmt.Sprintf("заметка %d", i))
		require.NoErrorf(t, err, "заметка %d обязана записываться", i)
	}
	return db
}

// copiesOf — копии базы path, лежащие рядом с ней.
func copiesOf(t *testing.T, path string) []string {
	t.Helper()
	found, err := filepath.Glob(path + ".*.bak")
	require.NoErrorf(t, err, "поиск копий рядом с %s", path)
	return found
}

// schemaVersion — версия схемы заметок в базе.
func schemaVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	v, err := readVersion(t.Context(), db, notesComponent)
	require.NoErrorf(t, err, "версия схемы обязана читаться")
	return v
}

// Миграция существующей схемы оставляет рядом с файлом копию базы до неё:
// копия открывается, несёт прежнюю версию схемы и все строки и проходит
// проверку целостности.
func TestMigrationOfExistingSchemaLeavesConsistentCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 3)

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps, quiet),
		"миграция существующей схемы обязана пройти")

	found := copiesOf(t, path)
	require.Lenf(t, found, 1, "перед миграцией обязана сниматься ровно одна копия: %v", found)
	backup, err := OpenReadOnly(t.Context(), found[0], Pool{})
	require.NoErrorf(t, err, "копия %s обязана открываться как база", found[0])
	t.Cleanup(func() { assert.NoErrorf(t, backup.Close(), "копия обязана закрываться") })
	assert.Equalf(t, 1, schemaVersion(t, backup), "копия обязана нести схему до миграции")
	var rows int
	require.NoErrorf(t, backup.QueryRowContext(t.Context(), `SELECT count(*) FROM notes`).Scan(&rows),
		"заметки копии обязаны читаться")
	assert.Equalf(t, 3, rows, "в копии обязаны быть все строки базы до миграции")
	var integrity string
	require.NoErrorf(t, backup.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity),
		"проверка целостности копии обязана исполняться")
	assert.Equalf(t, "ok", integrity, "копия обязана быть согласованной базой")
}

// Новая база копии не получает: откатывать в ней нечего.
func TestFreshDatabaseIsNotCopied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "база обязана открываться")
	t.Cleanup(func() { assert.NoErrorf(t, db.Close(), "база обязана закрываться") })

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps, quiet),
		"схема новой базы обязана заводиться")

	assert.Emptyf(t, copiesOf(t, path), "новой базе копия не нужна")
}

// Схема последней версии не мигрирует и копии не получает: обычный старт не
// копит файлы рядом с базой.
func TestCurrentSchemaIsNotCopied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 1)

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps[:1], quiet),
		"старт на схеме последней версии обязан проходить")

	assert.Emptyf(t, copiesOf(t, path), "схеме последней версии копия не нужна")
}

// Если копию некуда записать, миграция не выполняется: отказ называет причину,
// а схема остаётся прежней версии, с которой работает и предыдущая программа.
func TestFailedCopyRefusesMigration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root пишет и в каталог без права записи")
	}
	dir := t.TempDir()
	db := notesAtFirstVersion(t, filepath.Join(dir, "notes.db"), 1)
	closed := os.Chmod(dir, 0o500) //nolint:gosec // G302: каталог, а не файл
	require.NoErrorf(t, closed, "каталог базы обязан закрываться на запись")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: каталог, а не файл

	err := Migrate(t.Context(), db, notesComponent, notesSteps, quiet)

	require.Errorf(t, err, "миграция без копии обязана отказывать")
	assert.Containsf(t, err.Error(), "копия базы перед миграцией схемы notes не снята",
		"отказ обязан называть копию и компонент: %v", err)
	assert.Containsf(t, err.Error(), "миграция не выполнена", "отказ обязан говорить, что схема не тронута: %v", err)
	assert.Equalf(t, 1, schemaVersion(t, db), "схема без копии обязана остаться прежней версии")
}

// Снятая копия — запись info с путём и размером; запись говорит и о том, что
// копию удаляет администратор.
func TestCopyIsLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 2)
	var logged bytes.Buffer

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps, slog.New(slog.NewJSONHandler(&logged, nil))),
		"миграция существующей схемы обязана пройти")

	var record struct {
		Level, Msg, Component, Path string
		From, To                    int
		Bytes                       int64
	}
	require.NoErrorf(t, json.Unmarshal(logged.Bytes(), &record), "миграция обязана оставить одну запись: %s", &logged)
	found := copiesOf(t, path)
	require.Lenf(t, found, 1, "перед миграцией обязана сниматься ровно одна копия: %v", found)
	info, err := os.Stat(found[0])
	require.NoErrorf(t, err, "копия %s обязана читаться", found[0])
	want, err := filepath.EvalSymlinks(found[0])
	require.NoErrorf(t, err, "путь копии обязан разрешаться")
	assert.Equalf(t, "INFO", record.Level, "копия — штатное событие миграции: %s", &logged)
	assert.Containsf(t, record.Msg, "пока её не удалит администратор",
		"запись обязана говорить, кто удаляет копию: %s", &logged)
	assert.Equalf(t, want, record.Path, "запись обязана называть путь копии: %s", &logged)
	assert.Equalf(t, info.Size(), record.Bytes, "запись обязана называть размер копии: %s", &logged)
	assert.Equalf(t, []any{notesComponent, 1, 2}, []any{record.Component, record.From, record.To},
		"запись обязана называть компонент и версии миграции: %s", &logged)
}

// У базы в памяти файла нет: миграция идёт без копии, и решение остаётся в
// журнале, а рядом не появляется ничего.
func TestInMemoryDatabaseIsNotCopied(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	db, err := sql.Open("sqlite", ":memory:")
	require.NoErrorf(t, err, "база в памяти обязана открываться")
	t.Cleanup(func() { assert.NoErrorf(t, db.Close(), "база обязана закрываться") })
	db.SetMaxOpenConns(1) // у каждого соединения своя база в памяти
	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps[:1], quiet),
		"схема первой версии обязана заводиться")
	var logged bytes.Buffer

	err = Migrate(t.Context(), db, notesComponent, notesSteps, slog.New(slog.NewTextHandler(&logged, nil)))

	require.NoErrorf(t, err, "базе без файла копировать нечего, и миграция обязана пройти")
	assert.Equalf(t, 2, schemaVersion(t, db), "миграция обязана дойти до последней версии")
	assert.Containsf(t, logged.String(), "у базы нет файла", "решение не копировать обязано остаться в журнале")
	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "рабочий каталог обязан читаться")
	assert.Emptyf(t, entries, "у базы в памяти копия не появляется и в рабочем каталоге")
}

// Занятое имя копии — чужая копия той же секунды — не переписывается и не
// мешает миграции: копия получает следующее имя.
func TestOccupiedCopyNameIsNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db := notesAtFirstVersion(t, path, 1)
	now := time.Now()
	foreignBody := []byte("чужая копия")
	foreign := make([]string, 0, 3)
	for i := range 3 {
		at := now.Add(time.Duration(i) * time.Second).UTC().Format(copyTimeLayout)
		name := fmt.Sprintf("%s.%s-v1-%s.bak", path, notesComponent, at)
		require.NoErrorf(t, os.WriteFile(name, foreignBody, 0o600), "чужая копия %s обязана записываться", name)
		foreign = append(foreign, name)
	}

	require.NoErrorf(t, Migrate(t.Context(), db, notesComponent, notesSteps, quiet),
		"миграция обязана пройти и при занятом имени копии")

	for _, name := range foreign {
		body, err := os.ReadFile(name)
		require.NoErrorf(t, err, "чужая копия %s обязана остаться", name)
		assert.Truef(t, bytes.Equal(foreignBody, body), "чужая копия %s обязана остаться нетронутой", name)
	}
	assert.Lenf(t, copiesOf(t, path), len(foreign)+1, "миграция обязана снять свою копию под свободным именем")
}

// Два старта на одной базе старой схемы одновременно — не поддерживается, но
// и не ломается: копию снимает каждый, кто застал старую версию, шаги
// применяет один, и оба старта проходят.
func TestConcurrentMigrationsOfOlderSchemaBothSucceed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	first := notesAtFirstVersion(t, path, 1)
	second, err := Open(t.Context(), path, Pool{})
	require.NoErrorf(t, err, "второе подключение к базе обязано открываться")
	t.Cleanup(func() { assert.NoErrorf(t, second.Close(), "база обязана закрываться") })
	errs := make(chan error, 2)

	for _, db := range []*sql.DB{first, second} {
		go func() { errs <- Migrate(t.Context(), db, notesComponent, notesSteps, quiet) }()
	}

	for range 2 {
		require.NoErrorf(t, <-errs, "одновременная миграция обязана проходить")
	}
	assert.Equalf(t, 2, schemaVersion(t, first), "миграция обязана дойти до последней версии")
	found := copiesOf(t, path)
	require.NotEmptyf(t, found, "старт, применивший шаги, обязан был снять копию")
	for _, name := range found {
		backup, err := OpenReadOnly(t.Context(), name, Pool{})
		require.NoErrorf(t, err, "копия %s обязана открываться как база", name)
		assert.Equalf(t, 1, schemaVersion(t, backup), "копия %s обязана нести схему до миграции", name)
		assert.NoErrorf(t, backup.Close(), "копия обязана закрываться")
	}
}
