package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"bsetup-push/internal/backend/sqlite"
)

type Pool struct {
	OpTimeout    time.Duration
	MaxOpenConns int
	ReadOnly     bool
}

const (
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// ioTimeout длиннее срока операции: сборка мусора и миграции могут
	// работать дольше, но зависший сокет должен получить предел.
	ioTimeout = 30 * time.Second

	maxIdleConns    = 10
	connMaxIdleTime = 5 * time.Minute

	// connMaxLifetime позволяет перейти на новый сервер после смены DNS даже
	// при непрерывной нагрузке на пул.
	connMaxLifetime = 5 * time.Minute
)

func (p Pool) withDefaults() Pool {
	if p.OpTimeout <= 0 {
		p.OpTimeout = defaultOpTimeout
	}
	if p.MaxOpenConns <= 0 {
		p.MaxOpenConns = defaultMaxOpenConns
	}
	return p
}

// lockWait меньше срока операции: сервер завершает ожидание блокировки
// раньше клиента, сохраняя соединение в пуле.
func (p Pool) lockWait() time.Duration { return p.OpTimeout - p.OpTimeout/5 }

func connect(ctx context.Context, d *dialect, dsn string, p Pool) (*sql.DB, error) {
	var (
		db  *sql.DB
		err error
	)
	switch d.name {
	case DriverMySQL:
		db, err = mysqlPool(dsn, p)
	case DriverPostgres:
		db, err = postgresPool(dsn, p)
	case DriverSQLite:
		if p.ReadOnly {
			db, err = sqlite.OpenReadOnly(ctx, dsn, sqlite.Pool{OpTimeout: p.OpTimeout, MaxOpenConns: p.MaxOpenConns})
			break
		}
		fallthrough
	default:
		db, err = sqlite.Open(ctx, dsn, sqlite.Pool{OpTimeout: p.OpTimeout, MaxOpenConns: p.MaxOpenConns})
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(p.MaxOpenConns)
	db.SetMaxIdleConns(min(maxIdleConns, p.MaxOpenConns))
	db.SetConnMaxIdleTime(connMaxIdleTime)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db, nil
}

func mysqlPool(dsn string, p Pool) (*sql.DB, error) {
	target, err := mysqlDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg, err := gomysql.ParseDSN(target)
	if err != nil {
		return nil, fmt.Errorf("sqldb: открытие базы (%s): %w", DriverMySQL, err)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = p.OpTimeout
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = max(ioTimeout, p.OpTimeout)
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = max(ioTimeout, p.OpTimeout)
	}
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	if _, set := cfg.Params["innodb_lock_wait_timeout"]; !set {
		// MySQL принимает innodb_lock_wait_timeout в целых секундах от единицы.
		cfg.Params["innodb_lock_wait_timeout"] = strconv.Itoa(max(1, int(p.lockWait()/time.Second)))
	}
	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("sqldb: открытие базы (%s): %w", DriverMySQL, err)
	}
	return sql.OpenDB(connector), nil
}

// postgresPool по умолчанию использует READ COMMITTED: более строгая
// изоляция вызывает конфликты счётчика при конкурентных партиях
// (ADR-0040, ADR-0084). Настройка оператора не переопределяется.
func postgresPool(dsn string, p Pool) (*sql.DB, error) {
	target, err := postgresDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(target)
	if err != nil {
		return nil, postgresRefusal(err)
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = p.OpTimeout
	}
	if !pgParamSet(cfg.RuntimeParams, "lock_timeout") {
		cfg.RuntimeParams["lock_timeout"] = strconv.FormatInt(max(1, p.lockWait().Milliseconds()), 10)
	}
	if !pgParamSet(cfg.RuntimeParams, "default_transaction_isolation") {
		cfg.RuntimeParams["default_transaction_isolation"] = "read committed"
	}
	return stdlib.OpenDB(*cfg), nil
}
