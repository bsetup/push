//go:build backends

package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func retryDrafts(ref channel.Ref) []push.Draft {
	return []push.Draft{
		{Message: &pb.OutgoingMessage{Body: "а", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
		{Message: &pb.OutgoingMessage{Body: "б", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
	}
}

func seedCounter(t *testing.T, st *Store) protocol.MessageID {
	t.Helper()
	id, err := storestress.Publish(t.Context(), st, "portal", "до", 3600, storestress.RandomRef(t))
	require.NoErrorf(t, err, "опорная публикация создаёт счётчик и собственный канал")
	return id
}

// Sequence учитывает попытку даже при откате. Отложенный триггер возвращает
// отказ только на COMMIT, уже после записи всех тел и ссылок.
func deferredConflict(t *testing.T, db *sql.DB, code string, failures int, pause string) {
	t.Helper()
	execAdmin(t, db, "CREATE SEQUENCE attempts")
	execAdmin(t, db, fmt.Sprintf(`CREATE FUNCTION conflict() RETURNS trigger LANGUAGE plpgsql AS $$
		DECLARE attempt bigint := nextval('attempts');
		BEGIN %s
			IF attempt <= %d THEN RAISE SQLSTATE '%s'; END IF;
			RETURN NEW;
		END $$`, pause, failures, code))
	execAdmin(t, db, `CREATE CONSTRAINT TRIGGER conflict AFTER UPDATE ON counters
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION conflict()`)
}

func requireAttempts(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	err := db.QueryRowContext(t.Context(), "SELECT last_value FROM attempts").Scan(&got)
	require.NoErrorf(t, err, "счёт попыток должен читаться независимо от транзакции партии")
	require.Equalf(t, want, got, "считая также попытки, завершившиеся откатом")
}

func requireBatch(t *testing.T, st *Store, after protocol.MessageID, ref channel.Ref, ids []protocol.MessageID) {
	t.Helper()
	got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, after)
	require.NoErrorf(t, err, "история успешной партии должна читаться")
	require.Lenf(t, got, 2, "в истории только одна копия каждого сообщения")
	require.Lenf(t, ids, 2, "успешный Commit возвращает оба mid")
	for i, body := range []string{"а", "б"} {
		require.Equalf(t, body, got[i].GetBody(), "порядок черновиков в истории")
		require.Equalf(t, ids[i].Bytes(), got[i].GetId(), "Commit возвращает mid записанного тела")
		require.Equalf(t, after.Counter()+uint64(i)+1, ids[i].Counter(), "откат не расходует mid")
	}
	var counter uint64
	err = st.db.QueryRowContext(t.Context(), "SELECT counter FROM counters WHERE tenant = 'portal'").Scan(&counter)
	require.NoErrorf(t, err, "значение счётчика после фиксации должно читаться")
	require.Equalf(t, after.Counter()+2, counter, "в базе учтены два сообщения успешной попытки")
}

func TestCommitRetriesDefiniteRollbackAtCommit(t *testing.T) {
	for i, code := range []string{"40001", "40P01"} {
		t.Run(code, func(t *testing.T) {
			dsn := freshPostgres(t)
			st := openStress(t, DriverPostgres, dsn, nil)
			db := openAdmin(t, "pgx", dsn)
			first := seedCounter(t, st)
			deferredConflict(t, db, code, i+1, "")
			ref := storestress.RandomRef(t)
			drafts := retryDrafts(ref)
			ids, err := st.Commit(t.Context(), "portal", drafts)
			require.NoErrorf(t, err, "откатившаяся на COMMIT партия должна пройти после конфликта %s", code)
			requireAttempts(t, db, i+2)
			requireBatch(t, st, first, ref, ids)
			for j, want := range retryDrafts(ref) {
				require.Truef(t, proto.Equal(want.Message, drafts[j].Message), "повтор изменил черновик %d", j)
			}
		})
	}
}

func requireOnlySeed(t *testing.T, db *sql.DB, first protocol.MessageID) {
	t.Helper()
	var counter uint64
	var bodies, refs, active int
	err := db.QueryRowContext(t.Context(), `SELECT counter, (SELECT count(*) FROM messages),
		(SELECT count(*) FROM channel_index), (SELECT count(*) FROM channel_activity)
		FROM counters WHERE tenant = 'portal'`).Scan(&counter, &bodies, &refs, &active)
	require.NoErrorf(t, err, "независимый пул должен видеть счётчик и таблицы истории")
	require.Equalf(t, first.Counter(), counter, "отказ не расходует mid")
	require.Equalf(t, []int{1, 1, 1}, []int{bodies, refs, active}, "сохранилась только опорная публикация")
}

func requireRecovery(t *testing.T, st *Store, db *sql.DB, first protocol.MessageID) {
	t.Helper()
	execAdmin(t, db, "DROP TRIGGER conflict ON counters")
	id := seedCounter(t, st)
	require.Equalf(t, first.Counter()+1, id.Counter(), "после отказа выдача продолжается без разрыва")
}

func TestCommitConflictExhaustionIsDefinite(t *testing.T) {
	dsn := freshPostgres(t)
	st := openStress(t, DriverPostgres, dsn, nil)
	db := openAdmin(t, "pgx", dsn)
	first := seedCounter(t, st)
	deferredConflict(t, db, "40001", 10, "")
	ids, err := st.Commit(t.Context(), "portal", retryDrafts(storestress.RandomRef(t)))
	require.NotErrorIsf(t, err, push.ErrUncertain, "откат каждой попытки подтверждён сервером")
	var pg *pgconn.PgError
	require.ErrorAsf(t, err, &pg, "после исчерпания попыток возвращается отказ PostgreSQL")
	require.Equalf(t, "40001", pg.Code, "причина отката не скрывается")
	require.Nilf(t, ids, "mid оборванной партии не выдаются")
	requireAttempts(t, db, 3)
	requireOnlySeed(t, db, first)
	requireRecovery(t, st, db, first)
}

func TestCommitRetriesConflictCreatingCounter(t *testing.T) {
	dsn := freshPostgres(t)
	st := openStress(t, DriverPostgres, dsn, nil)
	db := openAdmin(t, "pgx", dsn)
	execAdmin(t, db, "CREATE SEQUENCE attempts")
	execAdmin(t, db, `CREATE FUNCTION conflict() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF nextval('attempts') = 1 THEN RAISE SQLSTATE '40001'; END IF; RETURN NEW; END $$`)
	execAdmin(t, db, `CREATE TRIGGER conflict BEFORE INSERT ON counters FOR EACH ROW EXECUTE FUNCTION conflict()`)
	ref := storestress.RandomRef(t)
	ids, err := st.Commit(t.Context(), "portal", retryDrafts(ref))
	require.NoErrorf(t, err, "конфликт при создании счётчика нового арендатора допускает повтор")
	requireAttempts(t, db, 2)
	requireBatch(t, st, protocol.MessageID{}, ref, ids)
}

func TestCommitRetriesConflictBetweenStatements(t *testing.T) {
	for _, tc := range []struct {
		driver, stage string
		fresh         space
		conflict      error
	}{
		{DriverMySQL, "тела", freshMySQL, &mysql.MySQLError{Number: 1213}},
		{DriverMySQL, "реестр", freshMySQL, &mysql.MySQLError{Number: 3101}},
		{DriverPostgres, "реестр", freshPostgres, &pgconn.PgError{Code: "40P01"}},
	} {
		t.Run(tc.driver+"/"+tc.stage, func(t *testing.T) {
			st := openStress(t, tc.driver, tc.fresh(t), nil)
			first := seedCounter(t, st)
			attempts := 0
			st.commitFault = func(at string) error {
				if at == tc.stage {
					attempts++
					if attempts == 1 {
						return tc.conflict
					}
				}
				return nil
			}
			ref := storestress.RandomRef(t)
			ids, err := st.Commit(t.Context(), "portal", retryDrafts(ref))
			require.NoErrorf(t, err, "конфликт между вставками допускает повтор всей партии")
			require.Equalf(t, 2, attempts, "стадию должны пройти обе попытки")
			requireBatch(t, st, first, ref, ids)
		})
	}
}

func TestCommitRetryUsesSingleOperationDeadline(t *testing.T) {
	dsn := freshPostgres(t)
	st, err := NewStore(t.Context(), StoreOptions{
		Driver: DriverPostgres, DSN: dsn, OpTimeout: 2500 * time.Millisecond,
	})
	require.NoErrorf(t, err, "хранилище с общим сроком операции должно открываться")
	t.Cleanup(func() { _ = st.Close() })
	db := openAdmin(t, "pgx", dsn)
	first := seedCounter(t, st)
	deferredConflict(t, db, "40001", 1, "PERFORM pg_sleep(1.6);")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ids, err := st.Commit(ctx, "portal", retryDrafts(storestress.RandomRef(t)))
	require.Errorf(t, err, "вторая фиксация не помещается в остаток общего срока операции")
	require.Nilf(t, ids, "при отказе фиксации mid не выдаются")
	requireAttempts(t, db, 2)
	requireOnlySeed(t, db, first)
	requireRecovery(t, st, db, first)
}
