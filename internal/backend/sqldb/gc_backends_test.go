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
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Открытая транзакция сборщика мусора не запирает публикации — ни в другой
// канал, ни в тот, чьи протухшие тела и ссылки она удаляет: у издателя срок
// ожидания блокировки — секунда (innodb_lock_wait_timeout = 1, lock_timeout =
// 1 с), и ожидание дольше него было бы отказом. Транзакция держится открытой
// швом gcHold на каждой своей стадии; пока она открыта, ожидающих блокировок в
// базе теста нет (performance_schema.data_lock_waits у MySQL, неполученные
// pg_locks соединений теста у PostgreSQL), а у MySQL сборщик не держит ни одной
// блокировки промежутка — только записи, которые удаляет. На стадии «каналы»
// транзакция удаляет строку реестра одного канала: публикация именно в этот
// канал ждёт эту строку — одно ожидание, до фиксации, — и проходит после неё.
// На коде до шага 18 сборщик шёл одной транзакцией REPEATABLE READ полным
// проходом по channel_index, и блокировки следующего ключа запирали вставку в
// любой канал на всё время прохода (П5-01, блокер Б4; критерий шага 18).
func TestOpenGCTransactionBlocksNoPublisher(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			locks := newLockProbe(t, driver, dsn)
			t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			clock := storestress.NewClock(t0)
			st := openStress(t, driver, locks.tag(t, dsn, "gc"), clock.Now)
			storestress.Fill(t, st, "portal", 300, 30, 1, 3600, 0)
			clock.Set(t0.Add(25 * time.Hour))
			pub := openStress(t, driver, locks.tag(t, impatient(t, driver, dsn), "pub"), clock.Now)
			patient := openStress(t, driver, locks.tag(t, dsn, "patient"), clock.Now)

			type hold struct{ stage, channel string }
			holds := make(chan hold)
			release := make(chan struct{})
			st.gcHold = func(stage, channel string) {
				holds <- hold{stage, channel}
				<-release
			}
			done := make(chan error, 1)
			go func() {
				_, err := st.CollectGarbage(context.Background())
				close(holds)
				done <- err
			}()

			stages := map[string]int{}
			var dropped *channel.Ref
			for h := range holds {
				stages[h.stage]++
				probes := map[string]channel.Ref{"другой канал": storestress.Ref(t, 1000)}
				if h.channel == "" {
					probes["канал, чьи тела и ссылки удаляются"] = storestress.Ref(t, 0)
				}
				for name, ref := range probes {
					_, err := storestress.Publish(t.Context(), pub, "portal", "свежее", 3600, ref)
					require.NoErrorf(t, err, "%s, стадия «%s»: публикация в %s при открытой транзакции сборщика обязана проходить",
						driver, h.stage, name)
				}
				assert.Zerof(t, locks.waits(t), "%s, стадия «%s»: при открытой транзакции сборщика никто не ждёт блокировок",
					driver, h.stage)
				if driver == DriverMySQL {
					assert.Zerof(t, locks.gaps(t),
						"%s, стадия «%s»: сборщик держит блокировки промежутков, а не только удаляемых записей", driver, h.stage)
				}
				if h.channel == "" || dropped != nil {
					release <- struct{}{}
					continue
				}

				// Публикация в канал, чью строку реестра транзакция удаляет:
				// ждёт ровно эту строку и проходит после фиксации.
				id, err := channel.ParseID(h.channel)
				require.NoErrorf(t, err, "идентификатор удаляемого канала обязан разбираться")
				dropped = &channel.Ref{Private: id}
				published := make(chan error, 1)
				go func() {
					_, err := storestress.Publish(context.Background(), patient, "portal", "в удаляемый", 3600, *dropped)
					published <- err
				}()
				require.EventuallyWithTf(t, func(c *assert.CollectT) {
					n, err := locks.waiting()
					if !assert.NoErrorf(c, err, "ожидания блокировок обязаны читаться") {
						return
					}
					assert.Equalf(c, 1, n, "ожидающих блокировок")
				}, 5*time.Second, 10*time.Millisecond,
					"%s: публикация в удаляемый канал обязана ждать строку реестра", driver)
				select {
				case err := <-published:
					t.Fatalf("%s: публикация в удаляемый канал прошла при открытой транзакции сборщика: %v", driver, err)
				default:
				}
				release <- struct{}{}
				require.NoErrorf(t, <-published, "%s: публикация в удаляемый канал обязана пройти после фиксации", driver)
			}
			require.NoErrorf(t, <-done, "%s: сборка мусора обязана проходить", driver)
			for _, stage := range []string{"тела", "ссылки", "каналы"} {
				assert.Positivef(t, stages[stage], "%s: шов gcHold обязан сработать на стадии «%s»", driver, stage)
			}
			require.NotNilf(t, dropped, "%s: стадия «каналы» обязана удалить хоть один канал", driver)
			assert.Containsf(t, history(t, st, *dropped), "в удаляемый",
				"%s: публикация, дождавшаяся строки реестра, обязана остаться в истории", driver)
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

// Канал, оживший между выборкой молчащих каналов и их удалением, не теряет ни
// строки реестра, ни истории: удаление перепроверяет last_mid в той же
// транзакции. Иначе при message_ttl > channel_ttl активный канал терял бы
// ссылки старше channel_ttl, но младше message_ttl, — ровно то, от чего
// ADR-0008. Гонка поставлена точкой остановки gcPause, а не нагрузкой.
func TestCollectGarbageKeepsChannelRevivedBeforeDrop(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			clock := storestress.NewClock(t0)
			st, err := NewStore(t.Context(), StoreOptions{
				Driver: driver, DSN: fresh(t), Now: clock.Now, MessageTTL: 24 * time.Hour, ChannelTTL: time.Hour,
			})
			require.NoErrorf(t, err, "%s: хранилище обязано открываться", driver)
			t.Cleanup(func() { _ = st.Close() })
			revived, quiet := storestress.Ref(t, 1), storestress.Ref(t, 2)
			for body, ref := range map[string]channel.Ref{"старое": revived, "старое тихое": quiet} {
				_, perr := storestress.Publish(t.Context(), st, "portal", body, 86400, ref)
				require.NoErrorf(t, perr, "%s: публикация «%s» обязана проходить", driver, body)
			}
			clock.Set(t0.Add(2 * time.Hour))

			paused := 0
			st.gcPause = func(channels []string) {
				paused++
				require.ElementsMatchf(t, []string{revived.Private.Hex(), quiet.Private.Hex()}, channels,
					"%s: в выборку обязаны попасть оба молчащих канала", driver)
				_, perr := storestress.Publish(context.Background(), st, "portal", "свежее", 86400, revived)
				require.NoErrorf(t, perr, "%s: свежая публикация обязана проходить", driver)
			}
			_, err = st.CollectGarbage(t.Context())
			require.NoErrorf(t, err, "%s: сборка мусора обязана проходить", driver)
			require.Equalf(t, 1, paused, "%s: точка остановки обязана сработать ровно раз", driver)
			st.gcPause = nil

			assert.Equalf(t, []string{"старое", "свежее"}, history(t, st, revived),
				"%s: канал, оживший между выборкой и удалением, сохраняет историю младше message_ttl", driver)
			assert.Emptyf(t, history(t, st, quiet), "%s: канал, так и молчавший, уходит целиком", driver)

			// Строка реестра тоже уцелела: следующий проход в ту же минуту
			// канал не трогает — он для него живой.
			_, err = st.CollectGarbage(t.Context())
			require.NoErrorf(t, err, "%s: повторная сборка мусора обязана проходить", driver)
			assert.Equalf(t, []string{"старое", "свежее"}, history(t, st, revived),
				"%s: у ожившего канала обязана уцелеть и строка реестра", driver)
		})
	}
}

// history — тела истории канала в порядке mid.
func history(t *testing.T, st *Store, ref channel.Ref) []string {
	t.Helper()
	got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "история канала обязана читаться")
	bodies := make([]string, 0, len(got))
	for _, m := range got {
		bodies = append(bodies, m.GetBody())
	}
	return bodies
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

// lockProbe — взгляд на блокировки сервера со служебного соединения. Считает
// только своё: пакеты тестов идут параллельно на одном сервере, и чужое
// ожидание не должно краснить этот тест. У MySQL своё — блокировки в базе
// теста, у PostgreSQL — соединения с application_name, выданными tag.
type lockProbe struct {
	driver string
	admin  *sql.DB
	db     string   // база MySQL теста
	apps   []string // application_name соединений теста у PostgreSQL
}

func newLockProbe(t *testing.T, driver, dsn string) *lockProbe {
	t.Helper()
	if driver == DriverMySQL {
		return &lockProbe{driver: driver, admin: openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv)), db: dbName(t, dsn)}
	}
	return &lockProbe{driver: driver, admin: openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv))}
}

// tag — строка подключения, соединения которой проба считает своими.
func (p *lockProbe) tag(t *testing.T, dsn, role string) string {
	t.Helper()
	if p.driver == DriverMySQL {
		return dsn
	}
	tagged, app := tagged(t, p.driver, dsn, "bspush_"+role)
	p.apps = append(p.apps, app)
	return tagged
}

// waits — сколько запросов блокировок теста сейчас ждут. Только для горутины
// теста: require останавливает её через FailNow; из чужой горутины —
// waiting.
func (p *lockProbe) waits(t *testing.T) int {
	t.Helper()
	n, err := p.waiting()
	require.NoErrorf(t, err, "ожидания блокировок обязаны читаться")
	return n
}

// waiting — то же, что waits, с ошибкой вместо остановки теста: условие
// Eventually исполняется в своей горутине.
func (p *lockProbe) waiting() (int, error) {
	var (
		n   int
		err error
	)
	if p.driver == DriverMySQL {
		err = p.admin.QueryRowContext(context.Background(),
			`SELECT count(*) FROM performance_schema.data_lock_waits w
			   JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
			  WHERE l.OBJECT_SCHEMA = ?`, p.db).Scan(&n)
	} else {
		err = p.admin.QueryRowContext(context.Background(),
			`SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			  WHERE NOT l.granted AND a.application_name = ANY($1)`, p.apps).Scan(&n)
	}
	return n, err
}

// blockedByGC — сколько ожиданий блокировок сейчас вызвал сборщик мусора. У
// MySQL это ожидания на таблицах истории базы теста: строку счётчика сборщик
// не трогает, а издатели одного арендатора ждут на ней друг друга. У
// PostgreSQL ожидание строки видно как ожидание транзакции, без таблицы,
// поэтому сборщик узнаётся по application_name своих соединений. Зовётся из
// горутины выборки, поэтому отдаёт ошибку, а не останавливает тест.
func (p *lockProbe) blockedByGC(db, app string) (int, error) {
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
	return n, err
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
func (p *lockProbe) gaps(t *testing.T) int {
	t.Helper()
	var n int
	require.NoErrorf(t, p.admin.QueryRowContext(context.Background(),
		`SELECT count(*) FROM performance_schema.data_locks
		  WHERE OBJECT_SCHEMA = ? AND LOCK_TYPE = 'RECORD' AND LOCK_MODE NOT LIKE '%REC_NOT_GAP%'`, p.db).Scan(&n),
		"блокировки обязаны читаться")
	return n
}
