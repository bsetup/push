//go:build backends

// Нагрузочные и отказные проверки sqlite из аудита П5 (docs/plans/02-audit.md).
// Живого сервиса им не нужно, но за тегом backends они по той же причине, что и
// тесты сетевых драйверов: секунды нагрузки в обычном make test не нужны.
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

// Два процесса на одном файле выдают mid без повторов и в порядке счётчика
// (FR-27, FR-32): блокировка файла sqlite и есть единственный арбитр.
func TestTwoPoolsOnOneFileIssueOrderedIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a := openStress(t, path, nil)
	b := openStress(t, path, nil)

	storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 16, 100)
}

// Партии двух пулов одного файла видны читателю третьего целиком и по
// порядку mid: у каждого пула своя очередь записи, и порядок между ними держит
// блокировка записи SQLite на всю транзакцию партии (ADR-0040).
func TestPartitionsOfTwoPoolsOnOneFileAreVisibleAsWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a, b, reader := openStress(t, path, nil), openStress(t, path, nil), openStress(t, path, nil)
	storestress.VisibleAcrossPools(t, []storestress.Store{a, b}, reader, "portal")
}

// Шестьдесят четыре издателя на двух пулах одного файла и параллельное
// чтение и переоткрытие базы — без единого отказа: ожидание блокировки
// укладывается в busy_timeout. Аудит П5 мерил задержки до 4,85 с при
// busy_timeout 5 с (П5-11): тест держит то, что отказов при этом нет.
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
	// Издатели останавливаются через две секунды, а не держат нагрузку до
	// конца: ожидание, начатое до этого момента, дослуживается очередью,
	// которая больше не растёт, и в busy_timeout укладывается.
	deadline := time.Now().Add(2 * time.Second)
	for w := range 64 {
		st := a
		if w%2 == 1 {
			st = b
		}
		// Канал разбирается в горутине теста: Ref отказывает через require
		// (СК-14).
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

// Сборщик мусора на крупной истории удаляет ровно протухшую половину и не
// мешает публикациям, идущим в это время из другого пула (ADR-0008).
func TestCollectGarbageOnLargeHistory(t *testing.T) {
	const n, channels = 10_000, 1_000
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "store.db")
	clock := storestress.NewClock(t0)
	st := openStress(t, path, clock.Now)

	// История заполняется одним писателем: этому случаю нужна большая
	// история, а не конкурентная запись — её голодание проверяет отдельный
	// случай ниже (П5-11).
	storestress.Fill(t, st, "portal", n/2, channels, 1, 86400, 0)
	clock.Set(t0.Add(20 * time.Hour))
	storestress.Fill(t, st, "portal", n/2, channels, 1, 86400, 0)
	clock.Set(t0.Add(25 * time.Hour))

	probe := openStress(t, path, storestress.NewClock(t0.Add(25*time.Hour)).Now)
	stop := make(chan struct{})
	results := make(chan storestress.Latency, 2)
	for i := range 2 {
		ref := storestress.Ref(t, channels+10+i) // в горутине теста: Ref отказывает через require (СК-14)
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

// Несколько писателей одного процесса на одном файле не голодают дольше
// busy_timeout: обработчик занятости sqlite несправедлив — ждущее соединение
// спит с растущей паузой, а соседи тем временем перехватывают блокировку
// снова и снова. На коде до шага 18 под -race четыре писателя за десять тысяч
// публикаций получают по нескольку SQLITE_BUSY с ожиданием ровно 5 с, и
// каждая такая публикация теряется для истории (П5-11; аудит П5 мерил
// задержки до 4,85 с).
func TestConcurrentWritersOnOnePoolNeverStarve(t *testing.T) {
	st := openStress(t, filepath.Join(t.TempDir(), "store.db"), nil)

	storestress.Fill(t, st, "portal", 10_000, 1_000, 4, 86400, 0)
}

// Писатели одного процесса не встречаются внутри SQLite вовсе: запись ждёт
// очереди процесса, а не обработчика занятости. Чтобы встреча была видна
// сразу, busy_timeout здесь — 20 мс: два писателя, столкнувшиеся на
// блокировке файла, получили бы SQLITE_BUSY почти на каждой публикации, а с
// очередью не получают ни разу (П5-11).
func TestWritersOfOnePoolNeverMeetInsideSQLite(t *testing.T) {
	st := openStress(t, filepath.Join(t.TempDir(), "store.db")+"?_pragma=busy_timeout(20)", nil)

	storestress.Fill(t, st, "portal", 2000, 100, 8, 86400, 0)
}

// Файл, в который процесс не может писать, — отказ при старте, а не сервер,
// который отвечает /readyz и теряет каждую публикацию (П5-10).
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
	// 0o444 намеренно: тест проверяет открытие базы без права записи.
	require.NoError(t, os.Chmod(path, 0o444)) //nolint:gosec // G302: см. строку выше
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	st, err = NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "база только для чтения обязана отвергаться при старте пробной записью")
}

// Испорченные страницы в середине базы — отказ при старте, а не сервер,
// который стартует и отказывает потом на чтении истории (П5-10).
func TestCorruptedPagesFailAtStartup(t *testing.T) {
	path := corruptedDatabase(t)

	st, err := NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "база с испорченными страницами обязана отвергаться при старте")
	assert.ErrorContainsf(t, err, "повреждена", "отказ обязан называть причину: %v", err)
}

// quick_check читает базу целиком, поэтому сам он идёт только у небольшого
// файла — иначе старт большой базы длился бы дольше TimeoutStartSec, — а
// флаг _quick_check в строке подключения включает его всегда или выключает
// совсем (П5-10).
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

// corruptedDatabase — файл базы с историей и испорченными страницами в
// середине.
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

// Файл, который вовсе не база sqlite, отвергается при старте уже сейчас:
// контроль к двум случаям выше — отказ обязан быть явным, а не пустой базой
// поверх чужого файла.
func TestGarbageFileFailsAtStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "garbage.db")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("garbage!", 1024)), 0o600))

	st, err := NewStore(t.Context(), path, Options{})
	if err == nil {
		_ = st.Close()
	}

	require.Errorf(t, err, "файл, не являющийся базой sqlite, обязан отвергаться при старте")
}
