//go:build backends

package sqldb

import (
	"context"
	"net/url"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
)

// Выдача mid не зависит от уровня изоляции, который СУБД даёт по умолчанию.
// Партия держит порядок строкой счётчика под блокировкой — правилом READ
// COMMITTED: у PostgreSQL при REPEATABLE READ и SERIALIZABLE UPDATE строки,
// которую соседняя транзакция изменила после снимка, и вставка строки
// счётчика, которую сосед завёл после снимка, отказывают с 40001. Умолчание
// базы или роли (ALTER ROLE … SET) — обычная политика администратора СУБД;
// без уровня сессии от драйвера партии двух процессов одного арендатора
// отказывали почти все (около 1500 из 1600). У MySQL выдаче mid уровень не
// важен: UPDATE строки счётчика блокирует её на любом, — сторож при
// SERIALIZABLE сессии.
func TestConcurrentCommitUnderStricterDefaultIsolation(t *testing.T) {
	t.Run(DriverMySQL, func(t *testing.T) {
		cfg, err := gomysql.ParseDSN(freshMySQL(t))
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		if cfg.Params == nil {
			cfg.Params = map[string]string{}
		}
		cfg.Params["transaction_isolation"] = "'SERIALIZABLE'"
		dsn := cfg.FormatDSN()

		a, b := openStress(t, DriverMySQL, dsn, nil), openStress(t, DriverMySQL, dsn, nil)
		storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 8, 100)
	})
	t.Run(DriverPostgres, func(t *testing.T) {
		dsn := freshPostgres(t)
		openStress(t, DriverPostgres, dsn, nil)
		u, err := url.Parse(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		schema := u.Query().Get("search_path")

		admin := openAdmin(t, "pgx", requireEnv(t, postgresDSNEnv))
		role := "ser_" + schema
		execAdmin(t, admin, "DROP ROLE IF EXISTS "+role)
		execAdmin(t, admin, "CREATE ROLE "+role+" LOGIN PASSWORD 'pw'")
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.Background(), "DROP OWNED BY "+role)
			_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+role)
		})
		execAdmin(t, admin, "ALTER ROLE "+role+" SET default_transaction_isolation = 'serializable'")
		execAdmin(t, admin, "GRANT USAGE ON SCHEMA "+schema+" TO "+role)
		execAdmin(t, admin, "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "+schema+" TO "+role)
		u.User = url.UserPassword(role, "pw")

		a, b := openStress(t, DriverPostgres, u.String(), nil), openStress(t, DriverPostgres, u.String(), nil)
		storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 8, 100)
	})
}
