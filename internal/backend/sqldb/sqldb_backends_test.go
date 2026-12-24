//go:build backends

package sqldb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/backend/storetest"
)

const (
	mysqlDSNEnv    = "TEST_MYSQL_DSN"
	postgresDSNEnv = "TEST_POSTGRES_DSN"
)

var seq atomic.Int64

// Схема PostgreSQL пуста, в отличие от базы, копирующей объекты template1.
type space func(t *testing.T) string

func requireEnv(t *testing.T, name string) string {
	t.Helper()
	dsn := os.Getenv(name)
	if dsn == "" {
		t.Skipf("%s не задан: тест драйвера sqldb требует живого сервера СУБД", name)
	}
	return dsn
}

// Метка различает параллельные прогоны и остатки упавшего прогона.
var runTag = func() string {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}()

// Имя не требует SQL-экранирования и достаточно коротко для
// пользователя MySQL с пределом 32 символа.
func spaceName() string {
	return "bspush_t_" + runTag + "_" + strconv.FormatInt(seq.Add(1), 10)
}

func freshMySQL(t *testing.T) string {
	t.Helper()

	base := requireEnv(t, mysqlDSNEnv)
	cfg, err := gomysql.ParseDSN(base)
	require.NoErrorf(t, err, "адрес %s обязан разбираться драйвером go-sql-driver/mysql", mysqlDSNEnv)

	admin, err := sql.Open("mysql", base)
	require.NoError(t, err)
	defer func() { _ = admin.Close() }()

	name := spaceName()
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoErrorf(t, err, "создание тестовой базы %s обязано пройти", name)
	t.Cleanup(func() { dropSpace(t, "mysql", base, "DROP DATABASE IF EXISTS "+name) })

	cfg.DBName = name
	return cfg.FormatDSN()
}

func freshPostgres(t *testing.T) string {
	t.Helper()

	base := requireEnv(t, postgresDSNEnv)
	u, err := url.Parse(base)
	require.NoErrorf(t, err, "адрес %s обязан разбираться как URL", postgresDSNEnv)

	admin, err := sql.Open("pgx", base)
	require.NoError(t, err)
	defer func() { _ = admin.Close() }()

	name := spaceName()
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoErrorf(t, err, "создание тестовой схемы %s обязано пройти", name)
	t.Cleanup(func() { dropSpace(t, "pgx", base, "DROP SCHEMA IF EXISTS "+name+" CASCADE") })

	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	return u.String()
}

// К t.Cleanup контекст теста уже отменён.
func dropSpace(t *testing.T, driver, dsn, stmt string) {
	t.Helper()

	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(context.Background(), stmt)
	require.NoErrorf(t, err, "уборка тестового пространства обязана пройти: %s", stmt)
}

func liveDialects() map[string]space {
	return map[string]space{
		DriverMySQL:    freshMySQL,
		DriverPostgres: freshPostgres,
	}
}

func TestDriversReportAvailabilityOfLiveDatabase(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			st := newTestStore(t, driver, dsn, storetest.Options{})
			pr := newTestPresence(t, dsn, presencetest.Options{})

			require.NoErrorf(t, st.Ping(t.Context()), "живая СУБД обязана считаться доступным хранилищем")
			require.NoErrorf(t, pr.Ping(t.Context()), "живая СУБД обязана считаться доступным присутствием")

			// Отдельный пул: t.Cleanup уже закрывает исходный.
			closed := newTestStore(t, driver, dsn, storetest.Options{})
			require.NoError(t, closed.Close())
			require.Errorf(t, closed.Ping(t.Context()), "закрытый пул доступным считаться не может")
		})
	}
}
