package sqlite

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// readOnlyOptions — хранилище на чтение с часами теста: история, записанная
// при testClock, по живым часам давно протухла бы.
func readOnlyOptions() Options {
	o := fixedOptions()
	o.ReadOnly = true
	return o
}

// listing — содержимое каталога: проверяемое свойство «ничего не создано»
// доказывается сравнением с тем, что было до вызова.
func listing(t *testing.T, dir string) []string {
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

// Хранилище на чтение базу не заводит: если файла нет, открытие отказывает и
// не создаёт ни файла, ни каталога. Подкоманда inspect от root до первого
// старта сервиса иначе оставила бы базу, принадлежащую root, и процесс serve
// не смог бы её открыть.
func TestReadOnlyStoreRefusesMissingFileAndCreatesNothing(t *testing.T) {
	root := t.TempDir()
	for name, dsn := range map[string]string{
		"нет файла":    filepath.Join(root, "store.db"),
		"нет каталога": filepath.Join(root, "новый", "store.db"),
	} {
		t.Run(name, func(t *testing.T) {
			before := listing(t, root)

			_, err := NewStore(t.Context(), dsn, readOnlyOptions())

			require.Errorf(t, err, "открытие на чтение несуществующей базы обязано отказывать")
			assert.Containsf(t, err.Error(), "не создаёт", "отказ обязан объяснять, почему базы нет: %v", err)
			assert.Equalf(t, before, listing(t, root), "открытие на чтение не создаёт ни файла, ни каталога")
		})
	}
}

// Базу, заведённую процессом serve и закрытую им, хранилище на чтение читает,
// не оставляя рядом ни журнала WAL, ни файла общей памяти: их создал бы
// читатель режима WAL, и после запуска от root процесс serve не смог бы их
// открыть. Запись через такое хранилище невозможна.
func TestReadOnlyStoreReadsWithoutLeavingFiles(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "store.db")
	ref := channel.Ref{Private: mustChannelID(t, testChannel)}
	writer, err := NewStore(t.Context(), dsn, fixedOptions())
	require.NoError(t, err)
	_, err = writer.Commit(t.Context(), testTenant, []push.Draft{draft("записано сервером", ref)})
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	before := listing(t, dir)

	reader, err := NewStore(t.Context(), dsn, readOnlyOptions())
	require.NoErrorf(t, err, "заведённая сервером база обязана открываться на чтение")
	got, err := reader.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	_, writeErr := reader.Commit(t.Context(), testTenant, []push.Draft{draft("из inspect", ref)})
	require.NoError(t, reader.Close())

	require.Lenf(t, got, 1, "история читается")
	assert.Equalf(t, "записано сервером", got[0].GetBody(), "тело сообщения дословно")
	require.Errorf(t, writeErr, "запись через хранилище на чтение невозможна")
	assert.Equalf(t, before, listing(t, dir), "чтение не оставляет рядом с базой новых файлов")
}

// Пока процесс serve держит базу открытой, читатель видит записанное им, в том
// числе ещё не перенесённое из журнала WAL в файл базы и записанное уже после
// того, как читатель открылся: живую базу он читает через журнал WAL, а не как
// неизменяемую. Записать через читателя нельзя и здесь.
func TestReadOnlyStoreSeesWritesOfLiveServer(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "store.db")
	ref := channel.Ref{Private: mustChannelID(t, testChannel)}
	writer, err := NewStore(t.Context(), dsn, fixedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.Commit(t.Context(), testTenant, []push.Draft{draft("до читателя", ref)})
	require.NoError(t, err)

	reader, err := NewStore(t.Context(), dsn, readOnlyOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	first, err := reader.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	_, err = writer.Commit(t.Context(), testTenant, []push.Draft{draft("после читателя", ref)})
	require.NoError(t, err)
	second, err := reader.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	_, writeErr := reader.Commit(t.Context(), testTenant, []push.Draft{draft("из inspect", ref)})

	assert.Lenf(t, first, 1, "запись живого сервера видна читателю")
	assert.Lenf(t, second, 2, "и запись, сделанная после открытия читателя")
	assert.Errorf(t, writeErr, "запись через хранилище на чтение невозможна и при живом сервере")
}

// Хранилище на чтение схему не заводит: файл без схемы получает отказ с
// объяснением, а подкоманда inspect, обещающая только читать, не оставляет в
// нём таблиц.
func TestReadOnlyStoreRefusesFileWithoutSchema(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "empty.db")
	require.NoError(t, os.WriteFile(dsn, nil, 0o600))

	_, err := NewStore(t.Context(), dsn, readOnlyOptions())

	require.Errorf(t, err, "файл без схемы обязан отвергаться")
	assert.Containsf(t, err.Error(), "схема", "отказ обязан называть причину: %v", err)
	info, statErr := os.Stat(dsn)
	require.NoError(t, statErr)
	assert.Zerof(t, info.Size(), "файл без схемы остаётся нетронутым")
}

// Схему старше программы хранилище на чтение отвергает и не мигрирует:
// миграцию исполняет процесс serve.
func TestReadOnlyStoreRefusesOlderSchema(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "store.db")
	writer, err := NewStore(t.Context(), dsn, fixedOptions())
	require.NoError(t, err)
	_, err = writer.db.ExecContext(t.Context(), `UPDATE schema_version SET version = 0 WHERE component = 'store'`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	_, err = NewStore(t.Context(), dsn, readOnlyOptions())

	require.Errorf(t, err, "схема старше программы обязана отвергаться")
	assert.Containsf(t, err.Error(), "версии 0, а программа ждёт", "отказ обязан называть версии: %v", err)
}

// Неизменяемым открывается только база WAL без файла общей памяти: у базы с
// журналом отката (оператор вправе задать journal_mode(DELETE)) файла общей
// памяти нет и при живом процессе serve, и неизменяемый читатель не увидел бы
// записанного им после открытия.
func TestReadOnlyStoreOnRollbackJournalSeesWritesOfLiveServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	ref := channel.Ref{Private: mustChannelID(t, testChannel)}
	writer, err := NewStore(t.Context(), path+"?_pragma=journal_mode(DELETE)", fixedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.Commit(t.Context(), testTenant, []push.Draft{draft("до читателя", ref)})
	require.NoError(t, err)

	reader, err := NewStore(t.Context(), path, readOnlyOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	first, err := reader.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	_, err = writer.Commit(t.Context(), testTenant, []push.Draft{draft("после читателя", ref)})
	require.NoError(t, err)
	second, err := reader.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)

	assert.Lenf(t, first, 1, "запись живого сервера видна читателю")
	assert.Lenf(t, second, 2, "и запись, сделанная после открытия читателя")
}
