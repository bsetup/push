package sqldb

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

func dirListing(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "чтение каталога %s", dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// Присутствие на чтение (inspect, ADR-0041) поверх файла SQLite базы не
// заводит: файла нет — отказ, и ничего не создано (П8-05).
func TestReadOnlyPresenceRefusesMissingFile(t *testing.T) {
	dir := t.TempDir()

	_, err := NewPresence(t.Context(), PresenceOptions{DSN: filepath.Join(dir, "новый", "presence.db"), ReadOnly: true})

	require.Errorf(t, err, "присутствие на чтение без файла обязано отказывать")
	assert.Containsf(t, err.Error(), "не создаёт", "отказ обязан объяснять причину: %v", err)
	assert.Emptyf(t, dirListing(t, dir), "ни каталога, ни файла")
}

// Присутствие на чтение читает метки и записи процессов, заведённые сервером,
// ничего не меняя: ни мёртвых записей не вычищает, ни файлов рядом с базой не
// оставляет.
func TestReadOnlyPresenceReadsWithoutChangingAnything(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "presence.db")
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
	server, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn, Now: clock.Now})
	require.NoError(t, err)
	require.NoError(t, server.Touch(t.Context(), "portal-a", []channel.Ref{ref}))
	require.NoError(t, server.PublishStats(t.Context(), push.ProcessStats{UID: "мёртвый"}))
	require.NoError(t, server.Close())
	before := dirListing(t, dir)

	clock.advance(10 * time.Second)
	var logged bytes.Buffer
	reader, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn, Now: clock.Now, ReadOnly: true,
		Logger: slog.New(slog.NewTextHandler(&logged, nil))})
	require.NoErrorf(t, err, "заведённая сервером база обязана открываться на чтение")
	online, err := reader.Online(t.Context(), "portal-a", []channel.Ref{ref})
	require.NoError(t, err)
	clock.advance(time.Hour)
	live, err := reader.Processes(t.Context())
	require.NoError(t, err)
	touchErr := reader.Touch(t.Context(), "portal-a", []channel.Ref{ref})
	require.NoError(t, reader.Close())

	assert.Equalf(t, []bool{true}, online, "метка сервера видна")
	assert.Emptyf(t, live, "протухшая запись процесса не выдаётся")
	require.Errorf(t, touchErr, "запись через присутствие на чтение невозможна")
	assert.Equalf(t, before, dirListing(t, dir), "чтение не оставляет рядом с базой новых файлов")
	assert.NotContainsf(t, logged.String(), "не вычищены",
		"чтение не пытается вычищать мёртвых и не пишет об этом ошибок: %s", logged.String())

	server, err = NewPresence(t.Context(), PresenceOptions{DSN: dsn, Now: clock.Now})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	var n int
	require.NoError(t, server.db.QueryRowContext(t.Context(), `SELECT count(*) FROM presence_processes`).Scan(&n))
	assert.Equalf(t, 1, n, "мёртвую запись на чтение не вычищают — это работа сервера")
}

// Арендаторы на чтение: таблицу не заводит, файла без схемы не меняет.
func TestReadOnlyTenantSchemaIsCheckedNotCreated(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	require.NoError(t, os.WriteFile(dsn, nil, 0o600))

	db, err := Open(t.Context(), DriverSQLite, dsn, Pool{ReadOnly: true})
	require.NoErrorf(t, err, "файл есть — открывается")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	err = CheckTenantSchema(t.Context(), db)

	require.Errorf(t, err, "таблицы арендаторов нет — отказ, а не CREATE TABLE")
	info, statErr := os.Stat(dsn)
	require.NoError(t, statErr)
	assert.Zerof(t, info.Size(), "файл без схемы остаётся нетронутым")
}

// Присутствие на чтение схему не мигрирует: файл без схемы — отказ, а не
// таблицы, заведённые подкомандой, которая обещает только читать.
func TestReadOnlyPresenceRefusesFileWithoutSchema(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "presence.db")
	require.NoError(t, os.WriteFile(dsn, nil, 0o600))

	_, err := NewPresence(t.Context(), PresenceOptions{DSN: dsn, ReadOnly: true})

	require.Errorf(t, err, "файл без схемы обязан отвергаться")
	assert.Containsf(t, err.Error(), "схема presence не заведена", "отказ обязан называть причину: %v", err)
	info, statErr := os.Stat(dsn)
	require.NoError(t, statErr)
	assert.Zerof(t, info.Size(), "файл без схемы остаётся нетронутым")
}
