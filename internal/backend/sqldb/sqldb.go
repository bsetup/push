package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"bsetup-push/internal/config"
)

const (
	DriverMySQL    = "mysql"
	DriverPostgres = "postgres"
	DriverSQLite   = "sqlite"
)

type DB struct {
	*sql.DB

	d    *dialect
	pool Pool
}

func (db *DB) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, db.pool.OpTimeout)
}

func Dialect(dsn string) string {
	switch config.SQLDialect(dsn) {
	case config.DriverPostgres:
		return DriverPostgres
	case config.DriverMySQL:
		return DriverMySQL
	default:
		return DriverSQLite
	}
}

// База арендаторов обязательна на старте: иначе запросы дали бы 4036.
func Open(ctx context.Context, driver, dsn string, pool Pool) (*DB, error) {
	db, err := openPool(ctx, driver, dsn, pool)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := db.op(ctx)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		if db.d.name == DriverSQLite {
			return nil, err
		}
		return nil, fmt.Errorf("sqldb: база недоступна (%s): %w", driver, err)
	}
	return db, nil
}

func openPool(ctx context.Context, driver, dsn string, pool Pool) (*DB, error) {
	d, err := dialectByName(driver)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("sqldb: пустая строка подключения для драйвера %q", driver)
	}
	pool = pool.withDefaults()

	db, err := connect(ctx, d, dsn, pool)
	if err != nil {
		return nil, err
	}
	return &DB{DB: db, d: d, pool: pool}, nil
}
