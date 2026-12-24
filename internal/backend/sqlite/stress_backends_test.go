//go:build backends

// Нагрузочные тесты требуют времени, хотя живые сервисы не нужны.
package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

func openStress(t *testing.T, path string, now func() time.Time) *Store {
	t.Helper()
	st, err := NewStore(t.Context(), path, Options{Now: now})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться на %s", path)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestTwoPoolsOnOneFileIssueOrderedIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a := openStress(t, path, nil)
	b := openStress(t, path, nil)

	storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 16, 100)
}

func TestPartitionsOfTwoPoolsOnOneFileAreVisibleAsWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a, b, reader := openStress(t, path, nil), openStress(t, path, nil), openStress(t, path, nil)
	storestress.VisibleAcrossPools(t, []storestress.Store{a, b}, reader, "portal")
}

func TestPublishersOnTwoPoolsNeverFail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a := openStress(t, path, nil)
	b := openStress(t, path, nil)
	reader := openStress(t, path, nil)

	var (
		wg        sync.WaitGroup
		published atomic.Int64
		failed    atomic.Int64
		first     atomic.Value
	)
	// После остановки издателей очередь перестаёт расти и успевает опустеть.
	deadline := time.Now().Add(2 * time.Second)
	for w := range 64 {
		st := a
		if w%2 == 1 {
			st = b
		}
		// Канал разбирается в горутине теста: Ref отказывает через require.
		ref := storestress.Ref(t, w)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				_, err := storestress.Publish(context.Background(), st, "portal", "x", 3600, ref)
				published.Add(1)
				if err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, err.Error())
				}
			}
		}()
	}
	readFailures := 0
	for time.Now().Before(deadline) {
		if _, err := reader.Since(
			context.Background(),
			"portal",
			[]channel.Ref{storestress.Ref(t, 1)},
			protocol.MessageID{},
		); err != nil {
			readFailures++
		}
		reopened, err := NewStore(context.Background(), path, Options{})
		if err != nil {
			readFailures++
			continue
		}
		_ = reopened.Close()
	}
	wg.Wait()

	assert.Zerof(t, failed.Load(), "из %d публикаций на двух пулах отказали %d, первая: %v",
		published.Load(), failed.Load(), first.Load())
	assert.Zerof(t, readFailures, "чтение и переоткрытие базы под нагрузкой не должны отказывать")
}

func TestCollectGarbageOnLargeHistory(t *testing.T) {
	const n, channels = 10_000, 1_000
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "store.db")
	clock := storestress.NewClock(t0)
	st := openStress(t, path, clock.Now)

	storestress.Fill(t, st, "portal", n/2, channels, 1, 86400, 0)
	clock.Set(t0.Add(20 * time.Hour))
	storestress.Fill(t, st, "portal", n/2, channels, 1, 86400, 0)
	clock.Set(t0.Add(25 * time.Hour))

	probe := openStress(t, path, storestress.NewClock(t0.Add(25*time.Hour)).Now)
	stop := make(chan struct{})
	results := make(chan storestress.Latency, 2)
	for i := range 2 {
		ref := storestress.Ref(t, channels+10+i) // в горутине теста: Ref отказывает через require
		go func() { results <- storestress.Probe(probe, "portal", stop, ref) }()
	}
	removed, err := st.CollectGarbage(context.Background())
	close(stop)
	for range 2 {
		p := <-results
		assert.Zerof(t, p.Errors, "публикации во время сборки мусора не должны отказывать, первая: %v", p.First)
	}

	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	assert.Equalf(t, n/2, removed, "сборщик обязан удалить ровно протухшую половину истории")
	var left int
	require.NoError(
		t,
		st.db.QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE tenant = 'portal'").Scan(&left),
	)
	assert.GreaterOrEqualf(t, left, n/2, "свежая половина истории обязана уцелеть")
}

func TestConcurrentWritersOnOnePoolNeverStarve(t *testing.T) {
	st := openStress(t, filepath.Join(t.TempDir(), "store.db"), nil)

	storestress.Fill(t, st, "portal", 10_000, 1_000, 4, 86400, 0)
}

// Короткий busy_timeout обнаруживает встречу писателей внутри SQLite.
func TestWritersOfOnePoolNeverMeetInsideSQLite(t *testing.T) {
	st := openStress(t, filepath.Join(t.TempDir(), "store.db")+"?_pragma=busy_timeout(20)", nil)

	storestress.Fill(t, st, "portal", 2000, 100, 8, 86400, 0)
}

func TestReadOnlyDatabaseFailsAtStartup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("под root права файла запись не ограничивают")
	}
	path := filepath.Join(t.TempDir(), "ro.db")
	st, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база обязана заводиться на записываемом файле")
	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	// Права 0o444: тест проверяет открытие базы без права записи.
	require.NoError(t, os.Chmod(path, 0o444)) //nolint:gosec // G302: см. строку выше
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	st, err = NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "база только для чтения обязана отвергаться при старте пробной записью")
}

func TestCorruptedPagesFailAtStartup(t *testing.T) {
	path := corruptedDatabase(t)

	st, err := NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "база с испорченными страницами обязана отвергаться при старте")
	assert.ErrorContainsf(t, err, "повреждена", "отказ обязан называть причину: %v", err)
}

func TestQuickCheckRunsBySizeOrByFlag(t *testing.T) {
	path := corruptedDatabase(t)
	start := func(dsn string) error {
		st, err := NewStore(t.Context(), dsn, Options{})
		if err == nil {
			_ = st.Close()
		}
		return err
	}

	require.NoErrorf(t, start(path+"?_quick_check=0"), "_quick_check=0 выключает проверку целостности")

	saved := quickCheckLimit
	quickCheckLimit = 1024
	t.Cleanup(func() { quickCheckLimit = saved })
	require.NoErrorf(t, start(path), "файл больше предела без флага при старте не проверяется")
	require.Errorf(t, start(path+"?_quick_check=1"), "_quick_check=1 проверяет файл любого размера")
}

func corruptedDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "corrupt.db")
	st, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база обязана заводиться")
	for i := range 2000 {
		_, perr := storestress.Publish(t.Context(), st, "portal", strings.Repeat("y", 200), 3600, storestress.Ref(t, i%50))
		require.NoErrorf(t, perr, "заполнение истории обязано проходить")
	}
	_, err = st.db.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoErrorf(t, err, "журнал WAL обязан сливаться в файл")
	require.NoErrorf(t, st.Close(), "база обязана закрываться")

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoErrorf(t, err, "файл базы обязан открываться на запись")
	fi, err := f.Stat()
	require.NoErrorf(t, err, "размер файла базы обязан читаться")
	_, err = f.WriteAt([]byte(strings.Repeat("\xde\xad", 2048)), fi.Size()/2)
	require.NoErrorf(t, err, "порча страниц обязана записываться")
	require.NoErrorf(t, f.Close(), "файл базы обязан закрываться")
	return path
}

func TestGarbageFileFailsAtStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "garbage.db")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("garbage!", 1024)), 0o600))

	st, err := NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "файл, не являющийся базой sqlite, обязан отвергаться при старте")
}
