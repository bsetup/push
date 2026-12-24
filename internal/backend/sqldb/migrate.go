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

// Версия схемы и миграции под блокировкой (ADR-0034). Схема компонента —
// хранилища, присутствия, арендаторов — описана списком шагов, и в
// schema_version записано число применённых. Старт сравнивает его одним
// SELECT: совпала версия — DDL не исполняется, и процесс работает под
// пользователем с одними правами DML. Не совпала — миграция идёт под
// блокировкой: одновременные первые старты кластера на пустой базе иначе
// сталкивались бы на CREATE TABLE.

// Компоненты схемы — группы таблиц со своей версией.
const (
	componentStore    = "store"
	componentPresence = "presence"
	componentTenants  = "tenants"
)

const (
	// migrateTimeout — предел миграции сетевой СУБД вместе с ожиданием
	// блокировки: сосед, стартующий одновременно, держит её на время своего
	// DDL. Миграцию файла SQLite он не ограничивает (см. migrate).
	migrateTimeout = time.Minute

	// lockPoll — пауза между попытками взять блокировку миграции MySQL.
	// GET_LOCK спрашивается без ожидания на сервере: ожидание дольше срока
	// чтения соединения оборвало бы его.
	lockPoll = 50 * time.Millisecond

	// mysqlLockName — имя блокировки миграции MySQL. GET_LOCK действует на
	// весь сервер, а не на базу, поэтому имя несёт базу: установки на разных
	// базах одного сервера друг друга не ждут. MD5 — потому что имя
	// блокировки не длиннее 64 символов, а имя базы бывает таким же.
	mysqlLockName = `CONCAT('bspush_schema_', MD5(IFNULL(DATABASE(), '')))`
)

// conn — то, на чём исполняется миграция: соединение под блокировкой MySQL
// или транзакция PostgreSQL.
type conn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// migrate приводит схему компонента к последней версии. log — журнал записи о
// копии файла SQLite перед миграцией (ADR-0072); у сетевых СУБД копию снимает
// администратор, и log не нужен.
func migrate(
	ctx context.Context,
	db *DB,
	component string,
	steps [][]string,
	log *slog.Logger,
) error {
	if db.d.name == DriverSQLite {
		// Транзакционный DDL, блокировка файла и копия перед миграцией — у
		// драйвера sqlite, второго описания здесь не заводится. Предел миграции
		// на файл не распространяется, как и у хранилища и арендаторов на файле
		// (ADR-0072): копия большой базы может идти дольше migrateTimeout и
		// отказывала бы на каждом старте, а ожидание блокировки файла
		// ограничивает busy_timeout соединения.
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
			// Версия — сразу за шагом, а не в конце: DDL MySQL фиксируется
			// сам, и миграция, оборванная на следующем шаге, иначе повторила
			// бы и этот. У PostgreSQL запись идёт в той же транзакции.
			if err := writeVersion(ctx, c, db.d, component, i+1); err != nil {
				return err
			}
		}
		return nil
	})
}

// checkVersion сверяет версию схемы компонента с программой, ничего не
// меняя: подключение на чтение (inspect, ADR-0041) схему не заводит и не
// мигрирует — это работа serve.
func checkVersion(ctx context.Context, db *DB, component string, steps [][]string) error {
	if db.d.name == DriverSQLite {
		return sqlite.CheckVersion(ctx, db.DB, component, steps)
	}
	// Сверка — сетевая операция порта, и срок у неё тот же, op_timeout: inspect
	// открывает базу с context.Background, и без срока ответ, зависший после
	// удачного Ping, держал бы сверку вечно (у MySQL сокет ограничивает
	// драйвер, у PostgreSQL — нет).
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

// writeVersion записывает версию компонента одним выражением: две команды
// подряд у MySQL — два автокоммита, и обрыв между ними терял бы запись.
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

// readVersion читает версию схемы компонента: нет строки — sql.ErrNoRows.
func readVersion(ctx context.Context, c interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, d *dialect, component string) (int, error) {
	var v int
	err := c.QueryRowContext(ctx, d.bind(`SELECT version FROM schema_version WHERE component = ?`), component).Scan(&v)
	return v, err
}

// mysqlExclusive исполняет миграцию под блокировкой GET_LOCK. Блокировка
// принадлежит сессии, поэтому вся миграция идёт на одном соединении, а
// отпускается она и явно, и закрытием сессии. DDL у MySQL не транзакционный:
// шаг, оборванный посередине, повторяется целиком — выражения первого шага
// идемпотентны (IF NOT EXISTS).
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

// postgresExclusive исполняет миграцию одной транзакцией под
// pg_advisory_xact_lock: DDL у PostgreSQL транзакционный, и блокировка
// отпускается вместе с фиксацией. Ключ блокировки несёт схему, в которой
// заводятся таблицы: установки в разных схемах одной базы друг друга не ждут.
// Сроки ожидания блокировок, которые драйвер ставит соединению по умолчанию,
// на миграцию не распространяются: её ограничивает migrateTimeout.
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

// ddlFailure дополняет отказ DDL подсказкой, когда причина — права: пустая
// схема и пользователь с одними правами DML — частая ошибка первого старта.
func ddlFailure(d *dialect, err error) error {
	if !d.denied(err) {
		return err
	}
	return fmt.Errorf("%w — схема не заведена или устарела, а прав на DDL у пользователя нет: "+
		"первый старт и старт новой версии идут под пользователем с правом CREATE (site/content/docs/deployment/sql.md)", err)
}
