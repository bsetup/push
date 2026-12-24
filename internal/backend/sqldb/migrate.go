package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/backend/sqlite"
)

const (
	componentStore    = "store"
	componentPresence = "presence"
	componentTenants  = "tenants"
)

const (
	migrateTimeout = time.Minute

	// Ожидание GET_LOCK на сервере может оборвать чтение соединения.
	lockPoll = 50 * time.Millisecond

	// GET_LOCK общий для сервера; имя ограничено 64 символами.
	mysqlLockName = `CONCAT('bspush_schema_', MD5(IFNULL(DATABASE(), '')))`
)

type conn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func migrate(
	ctx context.Context,
	db *DB,
	component string,
	steps [][]string,
	log *slog.Logger,
) error {
	if db.d.name == DriverSQLite {
		// Копия SQLite может длиться дольше сетевого migrateTimeout (ADR-0072).
		return sqlite.Migrate(ctx, db.DB, component, steps, log)
	}

	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()

	want := len(steps)
	if v, err := readVersion(ctx, db.DB, db.d, component); err == nil {
		if v == want {
			return nil
		}
		if v > want {
			return sqlite.NewerSchema(component, v, want)
		}
	}

	return db.d.exclusive(ctx, db.DB, func(c conn) error {
		if _, err := c.ExecContext(ctx, db.d.versionSchema); err != nil {
			return ddlFailure(db.d, fmt.Errorf("sqldb: таблица версий схемы (%s): %w", db.d.name, err))
		}
		v, err := readVersion(ctx, c, db.d, component)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqldb: версия схемы %s (%s): %w", component, db.d.name, err)
		}
		if v > want {
			return sqlite.NewerSchema(component, v, want)
		}
		for i := v; i < want; i++ {
			for _, stmt := range steps[i] {
				if _, err := c.ExecContext(ctx, stmt); err != nil {
					return ddlFailure(db.d, fmt.Errorf("sqldb: миграция схемы %s до версии %d (%s): %w",
						component, i+1, db.d.name, err))
				}
			}
			// DDL MySQL фиксируется сам: версия записывается после каждого шага.
			if err := writeVersion(ctx, c, db.d, component, i+1); err != nil {
				return err
			}
		}
		return nil
	})
}

func checkVersion(ctx context.Context, db *DB, component string, steps [][]string) error {
	if db.d.name == DriverSQLite {
		return sqlite.CheckVersion(ctx, db.DB, component, steps)
	}
	// Без срока зависшее соединение PostgreSQL может держать inspect вечно.
	ctx, cancel := db.op(ctx)
	defer cancel()
	want := len(steps)
	v, err := readVersion(ctx, db.DB, db.d, component)
	switch {
	case err != nil:
		return fmt.Errorf("sqldb: схема %s (%s) не заведена — подключение на чтение её не заводит, это делает serve: %w",
			component, db.d.name, err)
	case v > want:
		return sqlite.NewerSchema(component, v, want)
	case v < want:
		return fmt.Errorf("sqldb: схема %s (%s) версии %d, а программа ждёт %d — миграцию делает serve, "+
			"подключение на чтение схему не меняет", component, db.d.name, v, want)
	}
	return nil
}

// Два автокоммита MySQL потеряли бы версию при обрыве между ними.
func writeVersion(ctx context.Context, c conn, d *dialect, component string, version int) error {
	stmt := `INSERT INTO schema_version (component, version) VALUES (?, ?)
		ON CONFLICT (component) DO UPDATE SET version = EXCLUDED.version`
	args := []any{component, version}
	if d.name == DriverMySQL {
		stmt = `INSERT INTO schema_version (component, version) VALUES (?, ?) ON DUPLICATE KEY UPDATE version = ?`
		args = append(args, version)
	}
	if _, err := c.ExecContext(ctx, d.bind(stmt), args...); err != nil {
		return fmt.Errorf("sqldb: запись версии схемы %s: %w", component, err)
	}
	return nil
}

func readVersion(ctx context.Context, c interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, d *dialect, component string) (int, error) {
	var v int
	err := c.QueryRowContext(ctx, d.bind(`SELECT version FROM schema_version WHERE component = ?`), component).Scan(&v)
	return v, err
}

// GET_LOCK принадлежит сессии; DDL MySQL при обрыве повторяется целиком.
func mysqlExclusive(ctx context.Context, db *sql.DB, f func(conn) error) error {
	c, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqldb: соединение для миграции схемы (%s): %w", DriverMySQL, err)
	}
	defer func() { _ = c.Close() }()

	for {
		var got sql.NullInt64
		if err := c.QueryRowContext(ctx, `SELECT GET_LOCK(`+mysqlLockName+`, 0)`).Scan(&got); err != nil {
			return fmt.Errorf("sqldb: блокировка миграции схемы (%s): %w", DriverMySQL, err)
		}
		if !got.Valid {
			return fmt.Errorf("sqldb: блокировка миграции схемы (%s): GET_LOCK вернул NULL", DriverMySQL)
		}
		if got.Int64 == 1 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sqldb: блокировку миграции схемы (%s) держит другой процесс: %w", DriverMySQL, ctx.Err())
		case <-time.After(lockPoll):
		}
	}
	defer func() { _, _ = c.ExecContext(context.WithoutCancel(ctx), `DO RELEASE_LOCK(`+mysqlLockName+`)`) }()
	return f(c)
}

// Ключ включает схему: независимые установки не ждут друг друга.
func postgresExclusive(ctx context.Context, db *sql.DB, f func(conn) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqldb: транзакция миграции схемы (%s): %w", DriverPostgres, err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range []string{
		`SET LOCAL lock_timeout = 0`,
		`SET LOCAL statement_timeout = 0`,
		`SELECT pg_advisory_xact_lock(hashtext('bspush_schema:' || coalesce(current_schema(), '')))`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sqldb: блокировка миграции схемы (%s): %w", DriverPostgres, err)
		}
	}
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqldb: фиксация миграции схемы (%s): %w", DriverPostgres, err)
	}
	return nil
}

func ddlFailure(d *dialect, err error) error {
	if !d.denied(err) {
		return err
	}
	return fmt.Errorf("%w — схема не заведена или устарела, а прав на DDL у пользователя нет: "+
		"первый старт и старт новой версии идут под пользователем с правом CREATE (site/content/docs/deployment/sql.md)", err)
}
