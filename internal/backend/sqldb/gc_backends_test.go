//go:build backends

package sqldb

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/protocol"
)

// Открытая транзакция сборщика мусора не запирает публикации — ни в другой
// канал, ни в тот, чьи протухшие тела и ссылки она удаляет: у издателя срок ожидания
// блокировки — секунда (innodb_lock_wait_timeout = 1, lock_timeout = 1 с), и
// ожидание дольше него было бы отказом. Транзакция держится открытой швом
// gcHold на каждой своей стадии; пока она открыта, ожидающих блокировок нет
// вовсе (performance_schema.data_lock_waits у MySQL, неполученные pg_locks у
// PostgreSQL), а у MySQL сборщик не держит ни одной блокировки промежутка — только
// записи, которые удаляет. На коде до шага 18 сборщик шёл одной транзакцией
// REPEATABLE READ полным проходом по channel_index, и блокировки следующего
// ключа запирали вставку в любой канал на всё время прохода (П5-01, блокер Б4;
// критерий шага 18).
func TestOpenGCTransactionBlocksNoPublisher(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			clock := storestress.NewClock(t0)
			st := openStress(t, driver, dsn, clock.Now)
			storestress.Fill(t, st, "portal", 300, 30, 1, 3600, 0)
			clock.Set(t0.Add(25 * time.Hour))
			pub := openStress(t, driver, impatient(t, driver, dsn), clock.Now)
			locks := newLockProbe(t, driver)

			holds := make(chan string)
			release := make(chan struct{})
			st.gcHold = func(stage string) {
				holds <- stage
				<-release
			}
			done := make(chan error, 1)
			go func() {
				_, err := st.CollectGarbage(context.Background())
				close(holds)
				done <- err
			}()

			stages := 0
			for stage := range holds {
				stages++
				for name, ref := range map[string]int{"другой канал": 1000, "канал, который чистится": 0} {
					_, err := storestress.Publish(t.Context(), pub, "portal", "свежее", 3600, storestress.Ref(t, ref))
					assert.NoErrorf(t, err, "%s, стадия «%s»: публикация в %s при открытой транзакции сборщика обязана проходить",
						driver, stage, name)
				}
				assert.Zerof(t, locks.waits(t), "%s, стадия «%s»: при открытой транзакции сборщика никто не ждёт блокировок",
					driver, stage)
				if driver == DriverMySQL {
					assert.Zerof(t, locks.gaps(t, dbName(t, dsn)),
						"%s, стадия «%s»: сборщик держит блокировки промежутков, а не только удаляемых записей", driver, stage)
				}
				release <- struct{}{}
			}
			require.NoErrorf(t, <-done, "%s: сборка мусора обязана проходить", driver)
			assert.Positivef(t, stages, "%s: шов gcHold обязан сработать хоть раз — иначе проверять было нечего", driver)
		})
	}
}

// Холостой проход сборщика — протухшего нет — не берёт и не ждёт блокировок:
// чужая незафиксированная запись протухшего сообщения ему не помеха. На коде
// до шага 18 удаление по сроку шло блокирующим чтением по индексу и вставало в
// очередь за чужой строкой до innodb_lock_wait_timeout (П5-01: «холостой GC
// тоже запирает вставку»).
func TestIdleCollectGarbageWaitsForNoLock(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			clock := storestress.NewClock(t0)
			st := openStress(t, driver, dsn, clock.Now)

			holder := openAdmin(t, st.d.driver, normalizedDSN(t, st, dsn))
			tx, err := holder.BeginTx(t.Context(), nil)
			require.NoErrorf(t, err, "чужая транзакция обязана открываться")
			t.Cleanup(func() { _ = tx.Rollback() })
			old, err := protocol.NewMessageID(t0.Add(-48*time.Hour), 1)
			require.NoErrorf(t, err, "mid чужой записи обязан собираться")
			_, err = tx.ExecContext(t.Context(), st.d.bind(
				`INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)`),
				"portal", old.String(), []byte("x"), t0.Add(-47*time.Hour).Unix())
			require.NoErrorf(t, err, "чужая незафиксированная запись обязана вставляться")
			_, err = tx.ExecContext(t.Context(), st.d.bind(
				`INSERT INTO channel_index (tenant, public, channel, mid) VALUES (?, ?, ?, ?)`),
				"portal", 0, storestress.Ref(t, 5).Private.Hex(), old.String())
			require.NoErrorf(t, err, "чужая незафиксированная ссылка обязана вставляться")

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			start := time.Now()
			removed, err := st.CollectGarbage(ctx)
			elapsed := time.Since(start)

			require.NoErrorf(t, err, "%s: холостой проход сборщика обязан проходить", driver)
			assert.Zerof(t, removed, "%s: чужая незафиксированная запись сборщику не видна", driver)
			assert.Lessf(t, elapsed, time.Second, "%s: холостой проход ждал %s — он ждал чужую блокировку", driver, elapsed)
		})
	}
}

// impatient — строка подключения издателя с секундным сроком ожидания
// блокировки строки: ожидание дольше — отказ публикации.
func impatient(t *testing.T, driver, dsn string) string {
	t.Helper()
	if driver == DriverMySQL {
		cfg, err := gomysql.ParseDSN(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		if cfg.Params == nil {
			cfg.Params = map[string]string{}
		}
		cfg.Params["innodb_lock_wait_timeout"] = "1"
		return cfg.FormatDSN()
	}
	u, err := url.Parse(dsn)
	require.NoErrorf(t, err, "строка подключения обязана разбираться")
	q := u.Query()
	q.Set("lock_timeout", "1000")
	u.RawQuery = q.Encode()
	return u.String()
}

func dbName(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := gomysql.ParseDSN(dsn)
	require.NoErrorf(t, err, "строка подключения обязана разбираться")
	return cfg.DBName
}

func normalizedDSN(t *testing.T, st *Store, dsn string) string {
	t.Helper()
	normalized, err := st.d.normalize(dsn)
	require.NoErrorf(t, err, "строка подключения обязана нормализоваться")
	return normalized
}

// lockProbe — взгляд на блокировки сервера со служебного соединения.
type lockProbe struct {
	driver string
	admin  *sql.DB
}

func newLockProbe(t *testing.T, driver string) lockProbe {
	t.Helper()
	if driver == DriverMySQL {
		return lockProbe{driver: driver, admin: openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv))}
	}
	return lockProbe{driver: driver, admin: openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv))}
}

// waits — сколько запросов блокировок сейчас ждут.
func (p lockProbe) waits(t *testing.T) int {
	t.Helper()
	query := `SELECT count(*) FROM pg_locks WHERE NOT granted`
	if p.driver == DriverMySQL {
		query = `SELECT count(*) FROM performance_schema.data_lock_waits`
	}
	var n int
	require.NoErrorf(t, p.admin.QueryRowContext(context.Background(), query).Scan(&n), "ожидания блокировок обязаны читаться")
	return n
}

// blockedByGC — сколько ожиданий блокировок сейчас вызвал сборщик мусора. У
// MySQL это ожидания на таблицах истории базы теста: строку счётчика сборщик
// не трогает, а издатели одного арендатора ждут на ней друг друга. У
// PostgreSQL ожидание строки видно как ожидание транзакции, без таблицы,
// поэтому сборщик узнаётся по application_name своих соединений.
func (p lockProbe) blockedByGC(t *testing.T, db, app string) int {
	t.Helper()
	var (
		n   int
		err error
	)
	if p.driver == DriverMySQL {
		err = p.admin.QueryRowContext(context.Background(),
			`SELECT count(*) FROM performance_schema.data_lock_waits w
			   JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
			  WHERE l.OBJECT_SCHEMA = ? AND l.OBJECT_NAME <> 'counters'`, db).Scan(&n)
	} else {
		err = p.admin.QueryRowContext(context.Background(),
			`SELECT count(*) FROM pg_stat_activity w
			  CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS b(pid)
			   JOIN pg_stat_activity g ON g.pid = b.pid
			  WHERE g.application_name = $1`, app).Scan(&n)
	}
	require.NoErrorf(t, err, "ожидания блокировок обязаны читаться")
	return n
}

// tagged — строка подключения, соединения которой узнаются на сервере: у
// PostgreSQL — по application_name. У MySQL метка не нужна (blockedByGC
// смотрит на таблицы), и строка возвращается как есть.
func tagged(t *testing.T, driver, dsn, tag string) (string, string) {
	t.Helper()
	if driver == DriverMySQL {
		return dsn, ""
	}
	u, err := url.Parse(dsn)
	require.NoErrorf(t, err, "строка подключения обязана разбираться")
	q := u.Query()
	app := tag + "_" + q.Get("search_path")
	q.Set("application_name", app)
	u.RawQuery = q.Encode()
	return u.String(), app
}

// gaps — сколько блокировок промежутков (gap и next-key) держится в базе
// теста: у READ COMMITTED их быть не должно, только блокировки записей.
func (p lockProbe) gaps(t *testing.T, db string) int {
	t.Helper()
	var n int
	require.NoErrorf(t, p.admin.QueryRowContext(context.Background(),
		`SELECT count(*) FROM performance_schema.data_locks
		  WHERE OBJECT_SCHEMA = ? AND LOCK_TYPE = 'RECORD' AND LOCK_MODE NOT LIKE '%REC_NOT_GAP%'`, db).Scan(&n),
		"блокировки обязаны читаться")
	return n
}
