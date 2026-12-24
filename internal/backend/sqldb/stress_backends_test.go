//go:build backends

package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func openStress(t *testing.T, driver, dsn string, now func() time.Time) *Store {
	t.Helper()
	st, err := NewStore(t.Context(), StoreOptions{Driver: driver, DSN: dsn, Now: now})
	require.NoErrorf(t, err, "хранилище %s обязано открываться", driver)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestTwoPoolsIssueOrderedIDsOnLiveDatabase(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			a := openStress(t, driver, dsn, nil)
			b := openStress(t, driver, dsn, nil)

			storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 8, 100)
		})
	}
}

func TestPartitionsOfTwoPoolsAreVisibleAsWhole(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			a, b, reader := openStress(t, driver, dsn, nil), openStress(t, driver, dsn, nil), openStress(t, driver, dsn, nil)
			storestress.VisibleAcrossPools(t, []storestress.Store{a, b}, reader, "portal")
		})
	}
}

// Часы сервера должны обогнать первую секунду счётчика (ADR-0040).
func TestWipeInSameSecondNeverIssuesSmallerID(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := openStress(t, driver, fresh(t), nil)
			ref := storestress.RandomRef(t)
			for round := range 3 {
				last := storestress.PastFreshSecond(t, st, "portal", ref)
				for range 50 {
					id, err := storestress.Publish(t.Context(), st, "portal", "до очистки", 3600, ref)
					require.NoErrorf(t, err, "публикация обязана проходить")
					last = id
				}
				_, err := st.db.ExecContext(t.Context(), "DELETE FROM counters")
				require.NoErrorf(t, err, "очистка таблицы счётчиков обязана проходить")

				after, err := storestress.Publish(t.Context(), st, "portal", "после очистки", 3600, ref)
				require.NoErrorf(t, err, "публикация после очистки обязана проходить")
				assert.Positivef(t, after.Compare(last),
					"раунд %d: mid после очистки %s обязан быть больше уже выданного %s", round, after, last)
			}
		})
	}
}

func TestServerSecondIsNotRoundedUp(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := openStress(t, driver, fresh(t), nil)
			ref := storestress.RandomRef(t)
			storestress.PastFreshSecond(t, st, "portal", ref)
			ahead := 0
			for range 40 {
				id, err := storestress.Publish(t.Context(), st, "portal", "проба", 3600, ref)
				require.NoErrorf(t, err, "публикация обязана проходить")
				if id.Created().After(time.Now()) {
					ahead++
				}
				// Пауза — не ожидание события, а выборка: следующий вызов
				// попадает на другую долю секунды.
				time.Sleep(37 * time.Millisecond)
			}
			assert.Zerof(t, ahead, "%s: mid с секундой из будущего — %d из 40", driver, ahead)
		})
	}
}

func TestCounterOverflowFailsWithoutTouchingOtherTenant(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := openStress(t, driver, fresh(t), nil)
			ref := storestress.RandomRef(t)
			_, err := storestress.Publish(t.Context(), st, "portal", "заводит счётчик", 3600, ref)
			require.NoErrorf(t, err, "первая публикация обязана заводить строку счётчика")
			_, err = st.db.ExecContext(t.Context(), st.d.bind("UPDATE counters SET counter = ? WHERE tenant = ?"),
				int64(9999999999999998), "portal")
			require.NoErrorf(t, err, "счётчик обязан подводиться к пределу")

			_, err = st.Commit(t.Context(), "portal", []push.Draft{
				{Message: &pb.OutgoingMessage{Body: "a", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
				{Message: &pb.OutgoingMessage{Body: "b", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
			})
			require.Errorf(t, err, "партия, не помещающаяся в остаток счётчика, обязана отказывать")
			last, err := storestress.Publish(t.Context(), st, "portal", "последнее", 3600, ref)
			require.NoErrorf(t, err, "последнее допустимое значение счётчика обязано выдаваться")
			assert.Equalf(t, uint64(9999999999999999), last.Counter(), "предельное значение — шестнадцать девяток")
			_, err = storestress.Publish(t.Context(), st, "portal", "за пределом", 3600, ref)
			require.Errorf(t, err, "выдача за пределом обязана отказывать")
			_, err = storestress.Publish(t.Context(), st, "portal", "снова", 3600, ref)
			require.Errorf(t, err, "отказ за пределом обязан повторяться, а не откатывать счётчик")
			_, err = storestress.Publish(t.Context(), st, "other", "сосед", 3600, ref)
			assert.NoErrorf(t, err, "исчерпанный счётчик одного арендатора не задевает другого")
		})
	}
}

func TestLargeAndMultibyteBodiesRoundTrip(t *testing.T) {
	bodies := map[string]string{
		"1 МиБ ASCII":  strings.Repeat("a", 1<<20),
		"1 МиБ эмодзи": strings.Repeat("😀", (1<<20)/4),
		"8 МиБ ASCII":  strings.Repeat("b", 8<<20),
	}
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := openStress(t, driver, fresh(t), nil)
			for name, body := range bodies {
				ref := storestress.RandomRef(t)
				_, err := storestress.Publish(t.Context(), st, "portal", body, 3600, ref)
				require.NoErrorf(t, err, "%s: тело обязано записываться", name)

				got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, protocol.MessageID{})
				require.NoErrorf(t, err, "%s: история обязана читаться", name)
				require.Lenf(t, got, 1, "%s: в истории канала ровно одно сообщение", name)
				// Тела до 8 МиБ: Equalf при расхождении напечатал бы обе стороны
				// целиком.
				assert.Truef( //nolint:testifylint // compares: тела в мегабайты, см. строку выше
					t,
					got[0].GetBody() == body,
					"%s: тело обязано вернуться без изменений",
					name,
				)
			}
		})
	}
}

func TestTenantsDifferingByCaseAreIsolated(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := openStress(t, driver, fresh(t), nil)
			ref := storestress.Ref(t, 7)
			for _, pair := range [][2]string{{"Portal", "portal"}, {"café", "cafe"}, {"a", "a "}} {
				owner, other := pair[0], pair[1]
				_, err := storestress.Publish(t.Context(), st, owner, "секрет "+owner, 3600, ref)
				require.NoErrorf(t, err, "публикация арендатора %q обязана проходить", owner)

				got, err := st.Since(t.Context(), other, []channel.Ref{ref}, protocol.MessageID{})
				require.NoErrorf(t, err, "история арендатора %q обязана читаться", other)
				assert.Emptyf(t, got, "арендатор %q не должен видеть историю арендатора %q", other, owner)
				last, err := st.LastID(t.Context(), other, []channel.Ref{ref})
				require.NoErrorf(t, err, "последний mid арендатора %q обязан читаться", other)
				assert.Truef(t, last.IsZero(), "у арендатора %q нет своих сообщений, а LastID = %s", other, last)
			}
		})
	}
}

func TestStoreStartsWithDMLOnlyUserOnMigratedSchema(t *testing.T) {
	t.Run(DriverMySQL, func(t *testing.T) {
		dsn := freshMySQL(t)
		openStress(t, DriverMySQL, dsn, nil)
		cfg, err := gomysql.ParseDSN(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")

		admin := openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv))
		user := "dml_" + cfg.DBName
		execAdmin(t, admin, "DROP USER IF EXISTS '"+user+"'@'%'")
		execAdmin(t, admin, "CREATE USER '"+user+"'@'%' IDENTIFIED BY 'pw'")
		t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP USER IF EXISTS '"+user+"'@'%'") })
		execAdmin(t, admin, "GRANT SELECT, INSERT, UPDATE, DELETE ON "+cfg.DBName+".* TO '"+user+"'@'%'")
		cfg.User, cfg.Passwd = user, "pw"

		st, err := NewStore(t.Context(), StoreOptions{Driver: DriverMySQL, DSN: cfg.FormatDSN()})
		if err == nil {
			_ = st.Close()
		}
		require.NoErrorf(t, err, "пользователь с правами DML обязан стартовать на заведённой схеме")
	})
	t.Run(DriverPostgres, func(t *testing.T) {
		dsn := freshPostgres(t)
		openStress(t, DriverPostgres, dsn, nil)
		u, err := url.Parse(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		schema := u.Query().Get("search_path")

		admin := openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv))
		role := "dml_" + schema
		execAdmin(t, admin, "DROP ROLE IF EXISTS "+role)
		execAdmin(t, admin, "CREATE ROLE "+role+" LOGIN PASSWORD 'pw'")
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.Background(), "DROP OWNED BY "+role)
			_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+role)
		})
		execAdmin(t, admin, "GRANT USAGE ON SCHEMA "+schema+" TO "+role)
		execAdmin(t, admin, "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "+schema+" TO "+role)
		u.User = url.UserPassword(role, "pw")

		st, err := NewStore(t.Context(), StoreOptions{Driver: DriverPostgres, DSN: u.String()})
		if err == nil {
			_ = st.Close()
		}
		require.NoErrorf(t, err, "роль с правами DML обязана стартовать на заведённой схеме")
	})
}

func TestDMLOnlyUserOnEmptySchemaIsToldWhy(t *testing.T) {
	t.Run(DriverMySQL, func(t *testing.T) {
		cfg, err := gomysql.ParseDSN(freshMySQL(t))
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		admin := openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv))
		user := "dml_" + cfg.DBName
		execAdmin(t, admin, "DROP USER IF EXISTS '"+user+"'@'%'")
		execAdmin(t, admin, "CREATE USER '"+user+"'@'%' IDENTIFIED BY 'pw'")
		t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP USER IF EXISTS '"+user+"'@'%'") })
		execAdmin(t, admin, "GRANT SELECT, INSERT, UPDATE, DELETE ON "+cfg.DBName+".* TO '"+user+"'@'%'")
		cfg.User, cfg.Passwd = user, "pw"

		_, err = NewStore(t.Context(), StoreOptions{Driver: DriverMySQL, DSN: cfg.FormatDSN()})

		require.Errorf(t, err, "пустая схема без прав на DDL обязана давать отказ")
		assert.Containsf(t, err.Error(), "прав на DDL", "отказ обязан называть причину: %v", err)
	})
	t.Run(DriverPostgres, func(t *testing.T) {
		u, err := url.Parse(freshPostgres(t))
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		schema := u.Query().Get("search_path")
		admin := openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv))
		role := "dml_" + schema
		execAdmin(t, admin, "DROP ROLE IF EXISTS "+role)
		execAdmin(t, admin, "CREATE ROLE "+role+" LOGIN PASSWORD 'pw'")
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.Background(), "DROP OWNED BY "+role)
			_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+role)
		})
		execAdmin(t, admin, "GRANT USAGE ON SCHEMA "+schema+" TO "+role)
		u.User = url.UserPassword(role, "pw")

		_, err = NewStore(t.Context(), StoreOptions{Driver: DriverPostgres, DSN: u.String()})

		require.Errorf(t, err, "пустая схема без прав на DDL обязана давать отказ")
		assert.Containsf(t, err.Error(), "прав на DDL", "отказ обязан называть причину: %v", err)
	})
}

func TestNewerSchemaIsRefusedAtStartup(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			st := openStress(t, driver, dsn, nil)
			_, err := st.db.ExecContext(
				t.Context(),
				st.d.bind(`UPDATE schema_version SET version = ? WHERE component = ?`),
				99,
				"store",
			)
			require.NoErrorf(t, err, "версия схемы обязана записываться")

			_, err = NewStore(t.Context(), StoreOptions{Driver: driver, DSN: dsn})

			require.Errorf(t, err, "схема новее программы обязана отвергаться")
			assert.ErrorIsf(t, err, sqlite.ErrSchemaNewer, "отказ обязан называться схемой новее программы: %v", err)
		})
	}
}

func openAdmin(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	require.NoErrorf(t, err, "административное подключение %s обязано открываться", driver)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execAdmin(t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), stmt)
	require.NoErrorf(t, err, "административное выражение обязано проходить: %s", stmt)
}

func TestConcurrentFirstStartsOnEmptyDatabase(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			for round := range 6 {
				dsn := fresh(t)
				var (
					wg     sync.WaitGroup
					mu     sync.Mutex
					failed []string
				)
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						err := startOnce(driver, dsn)
						if err != nil {
							mu.Lock()
							failed = append(failed, err.Error())
							mu.Unlock()
						}
					}()
				}
				wg.Wait()
				assert.Emptyf(t, failed, "раунд %d: %d из 8 одновременных стартов отказали", round, len(failed))
			}
		})
	}
}

func startOnce(driver, dsn string) error {
	st, err := NewStore(context.Background(), StoreOptions{Driver: driver, DSN: dsn})
	if err != nil {
		return err
	}
	_ = st.Close()
	pr, err := NewPresence(context.Background(), PresenceOptions{DSN: dsn})
	if err != nil {
		return err
	}
	return pr.Close()
}

// О блокировке публикации судим по ожиданиям блокировок СУБД,
// а не по времени: это отличает блокировку сборщиком от нагрузки.
func TestCollectGarbageDoesNotBlockPublishers(t *testing.T) {
	const n, channels = 1_000_000, 10_000
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			gcDSN, app := tagged(t, driver, dsn, "bspush_gc")
			t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			clock := storestress.NewClock(t0.Add(25 * time.Hour))
			st := openStress(t, driver, gcDSN, clock.Now)
			bulkFill(t, st, "portal", n, channels, t0)
			locks := newLockProbe(t, driver, dsn)
			db := ""
			if driver == DriverMySQL {
				db = dbName(t, dsn)
			}

			probe := openStress(t, driver, dsn, clock.Now)
			stop := make(chan struct{})
			results := make(chan storestress.Latency, 4)
			for i := range 4 {
				ref := storestress.Ref(t, channels+100+i)
				if i >= 2 {
					ref = storestress.Ref(t, i)
				}
				go func() { results <- storestress.Probe(probe, "portal", stop, ref) }()
			}
			blocked := make(chan sampled, 1)
			go func() {
				blocked <- sample(stop, 5*time.Millisecond, func() (int, error) { return locks.blockedByGC(db, app) })
			}()
			gcStart := time.Now()
			removed, err := st.CollectGarbage(context.Background())
			gcTook := time.Since(gcStart)
			close(stop)
			var worst time.Duration
			for range 4 {
				p := <-results
				worst = max(worst, p.Max)
				assert.Zerof(t, p.Errors, "публикации во время сборки мусора не должны отказывать, первая: %v", p.First)
			}

			t.Logf("%s: сборка мусора %s, худшая публикация %s", driver, gcTook, worst)
			require.NoErrorf(t, err, "сборка мусора обязана проходить")
			assert.Equalf(t, n/2, removed, "сборщик обязан удалить ровно протухшую половину истории")
			waits := <-blocked
			require.NoErrorf(t, waits.err, "%s: ожидания блокировок обязаны читаться", driver)
			assert.Zerof(t, waits.worst, "%s: публикации ждали блокировок сборщика мусора", driver)
		})
	}
}

// Прямой INSERT ускоряет заполнение большой истории.
func bulkFill(t *testing.T, st *Store, tenant string, n, channels int, t0 time.Time) {
	t.Helper()
	body := []byte("\x12\x01m\x18\x80\xa3\x05")
	const batch = 500
	for start := 0; start < n; start += batch {
		var mq, iq strings.Builder
		mq.WriteString("INSERT INTO messages (tenant, mid, body, expires_at) VALUES ")
		iq.WriteString("INSERT INTO channel_index (tenant, public, channel, mid) VALUES ")
		var margs, iargs []any
		for i := start; i < min(start+batch, n); i++ {
			created := t0
			if i >= n/2 {
				created = t0.Add(20 * time.Hour)
			}
			id, err := protocol.NewMessageID(created, uint64(i+1))
			require.NoErrorf(t, err, "mid заполнения обязан собираться")
			if i > start {
				mq.WriteString(",")
				iq.WriteString(",")
			}
			mq.WriteString("(?,?,?,?)")
			iq.WriteString("(?,?,?,?)")
			margs = append(margs, tenant, id.String(), body, created.Add(24*time.Hour).Unix())
			iargs = append(iargs, tenant, 0, fmt.Sprintf("%032x", i%channels+1), id.String())
		}
		_, err := st.db.ExecContext(t.Context(), st.d.bind(mq.String()), margs...)
		require.NoErrorf(t, err, "заполнение messages обязано проходить")
		_, err = st.db.ExecContext(t.Context(), st.d.bind(iq.String()), iargs...)
		require.NoErrorf(t, err, "заполнение channel_index обязано проходить")
	}
}

func TestPoolStaysBoundedUnderLockedCounter(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			st := openStress(t, driver, dsn, nil)
			_, err := storestress.Publish(t.Context(), st, "hot", "m", 0)
			require.NoErrorf(t, err, "строка счётчика обязана заводиться")

			normalized, err := st.d.normalize(dsn)
			require.NoErrorf(t, err, "строка подключения обязана нормализоваться")
			locker := openAdmin(t, st.d.driver, normalized)
			tx, err := locker.BeginTx(t.Context(), nil)
			require.NoErrorf(t, err, "транзакция удержания обязана открываться")
			_, err = tx.ExecContext(t.Context(), st.d.bind("UPDATE counters SET counter = counter WHERE tenant = ?"), "hot")
			require.NoErrorf(t, err, "строка счётчика обязана блокироваться")

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var wg sync.WaitGroup
			var started atomic.Int64
			for range 300 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					started.Add(1)
					_, _ = storestress.Publish(ctx, st, "hot", "m", 0)
				}()
			}
			peak := 0
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				peak = max(peak, st.db.Stats().OpenConnections)
				time.Sleep(10 * time.Millisecond) // выборка, а не ожидание события
			}
			require.NoError(t, tx.Rollback())
			wg.Wait()

			assert.LessOrEqualf(t, peak, 32, "%s: при заблокированной строке счётчика пул вырос до %d соединений", driver, peak)
		})
	}
}

func TestLockedCounterNeitherPilesServerConnectionsNorOutlivesOpTimeout(t *testing.T) {
	const (
		opTimeout = 2 * time.Second
		maxConns  = 8
	)
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			probe := serverConnections(t, driver, dsn)
			st, err := NewStore(t.Context(), StoreOptions{
				Driver: driver, DSN: probe.dsn, OpTimeout: opTimeout, MaxOpenConns: maxConns,
			})
			require.NoErrorf(t, err, "хранилище %s обязано открываться", driver)
			t.Cleanup(func() { _ = st.Close() })
			_, err = storestress.Publish(t.Context(), st, "hot", "m", 0)
			require.NoErrorf(t, err, "строка счётчика обязана заводиться")

			unlock := lockCounterRow(t, driver, probe, "hot")

			stop := make(chan struct{})
			peak := make(chan sampled, 1)
			go func() { peak <- sample(stop, 20*time.Millisecond, probe.count) }()

			var (
				failed  atomic.Int64
				slowest atomic.Int64
			)
			for range 2 {
				var wg sync.WaitGroup
				for range 100 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						// Сторож теста длиннее op_timeout, чтобы проверить срок хранилища.
						ctx, cancel := context.WithTimeout(context.Background(), 3*opTimeout)
						defer cancel()
						start := time.Now()
						if _, err := storestress.Publish(ctx, st, "hot", "m", 0); err != nil {
							failed.Add(1)
						}
						elapsed := int64(time.Since(start))
						for {
							cur := slowest.Load()
							if elapsed <= cur || slowest.CompareAndSwap(cur, elapsed) {
								break
							}
						}
					}()
				}
				wg.Wait()
			}
			close(stop)
			sampledPeak := <-peak
			require.NoErrorf(t, sampledPeak.err, "%s: число соединений на сервере обязано читаться", driver)
			worst := sampledPeak.worst
			t.Logf("%s: отказов %d, самый долгий %s, соединений на сервере в пике %d",
				driver, failed.Load(), time.Duration(slowest.Load()), worst)

			assert.Equalf(
				t,
				int64(200),
				failed.Load(),
				"%s: при заблокированной строке счётчика выдача обязана отказывать",
				driver,
			)
			assert.LessOrEqualf(
				t,
				time.Duration(slowest.Load()),
				opTimeout+500*time.Millisecond,
				"%s: отказ обязан приходить за op_timeout = %s, самый долгий — %s",
				driver,
				opTimeout,
				time.Duration(slowest.Load()),
			)
			if driver == DriverPostgres {
				assert.LessOrEqualf(t, worst, maxConns,
					"%s: соединений процесса на сервере СУБД стало %d при max_open_conns = %d", driver, worst, maxConns)
			} else {
				// MySQL не отменяет серверное ожидание закрытием соединения;
				// lockWait ограничивает число зависших соединений.
				assert.LessOrEqualf(t, worst, 2*maxConns,
					"%s: соединений процесса на сервере СУБД стало %d при max_open_conns = %d", driver, worst, maxConns)
				assert.EventuallyWithTf(t, func(c *assert.CollectT) {
					n, err := probe.count()
					if !assert.NoErrorf(c, err, "число соединений на сервере обязано читаться") {
						return
					}
					assert.LessOrEqualf(c, n, maxConns, "соединений процесса на сервере СУБД")
				}, opTimeout, 50*time.Millisecond,
					"%s: висящие серверные потоки обязаны уходить за срок ожидания блокировки", driver)
			}
			unlock()
		})
	}
}

func TestLockWaitEndsWithServerErrorBeforeOpTimeout(t *testing.T) {
	const opTimeout = 3 * time.Second
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			probe := serverConnections(t, driver, fresh(t))
			st, err := NewStore(t.Context(), StoreOptions{Driver: driver, DSN: probe.dsn, OpTimeout: opTimeout})
			require.NoErrorf(t, err, "хранилище %s обязано открываться", driver)
			t.Cleanup(func() { _ = st.Close() })
			_, err = storestress.Publish(t.Context(), st, "hot", "m", 0)
			require.NoErrorf(t, err, "строка счётчика обязана заводиться")
			unlock := lockCounterRow(t, driver, probe, "hot")
			defer unlock()

			start := time.Now()
			_, err = storestress.Publish(t.Context(), st, "hot", "m", 0)
			elapsed := time.Since(start)

			require.Errorf(t, err, "%s: выдача на заблокированной строке обязана отказывать", driver)
			require.NotErrorIsf(t, err, context.DeadlineExceeded,
				"%s: ожидание обязана оборвать СУБД, а не срок операции у клиента: %v", driver, err)
			var (
				my *gomysql.MySQLError
				pg *pgconn.PgError
			)
			switch {
			case errors.As(err, &my):
				assert.Equalf(t, uint16(1205), my.Number, "%s: ожидается Lock wait timeout exceeded: %v", driver, err)
			case errors.As(err, &pg):
				assert.Equalf(t, "55P03", pg.Code, "%s: ожидается lock_not_available: %v", driver, err)
			default:
				t.Errorf("%s: ожидалась ошибка ожидания блокировки от сервера, получено %v", driver, err)
			}
			assert.Lessf(t, elapsed, opTimeout, "%s: отказ обязан прийти раньше срока операции, пришёл за %s", driver, elapsed)
		})
	}
}

type connProbe struct {
	driver string
	dsn    string
	admin  *sql.DB
	name   string // база MySQL или application_name PostgreSQL
}

func serverConnections(t *testing.T, driver, dsn string) connProbe {
	t.Helper()
	switch driver {
	case DriverMySQL:
		cfg, err := gomysql.ParseDSN(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		return connProbe{driver: driver, dsn: dsn, admin: openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv)), name: cfg.DBName}
	default:
		u, err := url.Parse(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		name := "bspush_pool_" + u.Query().Get("search_path")
		q := u.Query()
		q.Set("application_name", name)
		u.RawQuery = q.Encode()
		return connProbe{
			driver: driver,
			dsn:    u.String(),
			admin:  openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv)),
			name:   name,
		}
	}
}

func (p connProbe) count() (int, error) {
	query := `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`
	if p.driver == DriverMySQL {
		query = `SELECT count(*) FROM information_schema.PROCESSLIST WHERE DB = ?`
	}
	var n int
	err := p.admin.QueryRowContext(context.Background(), query, p.name).Scan(&n)
	return n, err
}

type sampled struct {
	worst int
	err   error
}

// require завершил бы горутину без отправки результата.
func sample(stop <-chan struct{}, every time.Duration, f func() (int, error)) sampled {
	var s sampled
	for {
		n, err := f()
		if err != nil && s.err == nil {
			s.err = err
		}
		s.worst = max(s.worst, n)
		select {
		case <-stop:
			return s
		case <-time.After(every): // выборка, а не ожидание события
		}
	}
}

func lockCounterRow(t *testing.T, driver string, p connProbe, tenant string) func() {
	t.Helper()
	conn, err := p.admin.Conn(t.Context())
	require.NoErrorf(t, err, "служебное соединение обязано открываться")
	// p.name — имя схемы, созданной самим тестом, не ввод; значение арендатора
	// идёт placeholder'ом.
	stmt := "UPDATE `" + p.name + "`.counters SET counter = counter WHERE tenant = ?" //nolint:gosec // G202: см. выше
	if driver != DriverMySQL {
		u, perr := url.Parse(p.dsn)
		require.NoErrorf(t, perr, "строка подключения обязана разбираться")
		stmt = `UPDATE ` + u.Query().Get("search_path") + `.counters SET counter = counter WHERE tenant = $1`
	}
	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoErrorf(t, err, "транзакция удержания обязана открываться")
	_, err = tx.ExecContext(t.Context(), stmt, tenant)
	require.NoErrorf(t, err, "строка счётчика обязана блокироваться")
	return func() {
		require.NoErrorf(t, tx.Rollback(), "транзакция удержания обязана откатываться")
		require.NoErrorf(t, conn.Close(), "служебное соединение обязано закрываться")
	}
}
