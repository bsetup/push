package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
)

var ErrSchemaNewer = errors.New("схема базы новее, чем знает программа")

const versionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
	component TEXT    NOT NULL PRIMARY KEY,
	version   INTEGER NOT NULL
) STRICT`

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// При отказе фиксации копия остаётся: исход транзакции неизвестен.
func Migrate(
	ctx context.Context,
	db *sql.DB,
	component string,
	steps [][]string,
	log *slog.Logger,
) error {
	if log == nil {
		log = slog.Default()
	}
	want := len(steps)
	var b backup
	if v, err := readVersion(ctx, db, component); err == nil {
		if v == want {
			return nil
		}
		if v > want {
			return NewerSchema(component, v, want)
		}
		if v > 0 {
			if b, err = backupBeforeMigration(ctx, db, component, v, want, log); err != nil {
				return err
			}
		}
	}
	atCommit, err := apply(ctx, db, component, steps, b.from)
	if err != nil && !atCommit {
		b.drop(component, log)
	}
	return err
}

// atCommit означает ошибку самой фиксации.
func apply(
	ctx context.Context,
	db *sql.DB,
	component string,
	steps [][]string,
	copiedFrom int,
) (atCommit bool, _ error) {
	want := len(steps)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("sqlite: миграция схемы %s: %w", component, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.ExecContext(ctx, versionSchema); err != nil {
		return false, fmt.Errorf("sqlite: таблица версий схемы: %w", err)
	}
	v, err := readVersion(ctx, tx, component)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("sqlite: версия схемы %s: %w", component, err)
	}
	if v > want {
		return false, NewerSchema(component, v, want)
	}
	if v > 0 && v < want && v != copiedFrom {
		// Копии этой версии нет; VACUUM INTO запрещён внутри транзакции.
		return false, copyRefusal(component,
			fmt.Errorf("схема версии %d прочитана только под блокировкой миграции", v))
	}
	for i := v; i < want; i++ {
		for _, stmt := range steps[i] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return false, fmt.Errorf("sqlite: миграция схемы %s до версии %d: %w", component, i+1, err)
			}
		}
		if err := writeVersion(ctx, tx, component, i+1); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return true, fmt.Errorf("sqlite: фиксация миграции схемы %s: %w", component, err)
	}
	return false, nil
}

// Нет строки компонента: версия 0 и sql.ErrNoRows.
func readVersion(ctx context.Context, q querier, component string) (int, error) {
	var v int
	err := q.QueryRowContext(ctx, `SELECT version FROM schema_version WHERE component = ?`, component).Scan(&v)
	return v, err
}

func writeVersion(ctx context.Context, tx *sql.Tx, component string, version int) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version (component, version) VALUES (?, ?)
		ON CONFLICT (component) DO UPDATE SET version = excluded.version`, component, version); err != nil {
		return fmt.Errorf("sqlite: запись версии схемы %s: %w", component, err)
	}
	return nil
}

func NewerSchema(component string, have, want int) error {
	return fmt.Errorf("схема %s версии %d, а программа знает версии до %d — база заведена более новой bsetup-pushd: %w",
		component, have, want, ErrSchemaNewer)
}
