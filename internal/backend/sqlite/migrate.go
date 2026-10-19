package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Версия схемы и миграции (ADR-0034). Схема каждой группы таблиц — компонента
// (store, presence, tenants) — описывается списком шагов: шаг i переводит её
// из версии i в версию i+1, и версия, записанная в schema_version, — это число
// применённых шагов. До тега 1.0.0 правки DDL идут в первый шаг: версия 1 —
// схема на теге.
//
// Совпадение версии — единственный путь, который не трогает DDL вовсе: старт
// на заведённой схеме обходится одним SELECT и потому работает у пользователя
// с одними правами DML (П5-08).

// ErrSchemaNewer — схема заведена более новой версией программы. Откатить её
// нечем, а работать со схемой, которой программа не знает, нельзя: отказ.
var ErrSchemaNewer = errors.New("схема базы новее, чем знает программа")

// versionSchema — таблица версий. Одна на базу: компоненты различаются
// строкой, а не таблицей, — у хранилища, присутствия и арендаторов база
// бывает общей.
const versionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
	component TEXT    NOT NULL PRIMARY KEY,
	version   INTEGER NOT NULL
) STRICT`

// querier — то, на чём читается версия: база целиком или транзакция миграции.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Migrate приводит схему компонента к последней версии. Миграция идёт одной
// транзакцией с немедленной блокировкой записи (_txlock=immediate): у SQLite
// DDL транзакционный, поэтому одновременные старты двух процессов на одном
// файле применяют шаги ровно один раз, а оборванная миграция не оставляет
// половины таблиц.
func Migrate(ctx context.Context, db *sql.DB, component string, steps [][]string) error {
	want := len(steps)
	if v, err := readVersion(ctx, db, component); err == nil {
		if v == want {
			return nil
		}
		if v > want {
			return NewerSchema(component, v, want)
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: миграция схемы %s: %w", component, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.ExecContext(ctx, versionSchema); err != nil {
		return fmt.Errorf("sqlite: таблица версий схемы: %w", err)
	}
	v, err := readVersion(ctx, tx, component)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("sqlite: версия схемы %s: %w", component, err)
	}
	if v > want {
		return NewerSchema(component, v, want)
	}
	for i := v; i < want; i++ {
		for _, stmt := range steps[i] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("sqlite: миграция схемы %s до версии %d: %w", component, i+1, err)
			}
		}
	}
	if err := writeVersion(ctx, tx, component, want); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: фиксация миграции схемы %s: %w", component, err)
	}
	return nil
}

// readVersion читает версию схемы компонента. Нет таблицы версий — ошибка
// драйвера, нет строки компонента — sql.ErrNoRows с версией 0.
func readVersion(ctx context.Context, q querier, component string) (int, error) {
	var v int
	err := q.QueryRowContext(ctx, `SELECT version FROM schema_version WHERE component = ?`, component).Scan(&v)
	return v, err
}

// writeVersion записывает версию компонента. Удаление и вставка, а не
// «вставить или обновить»: под блокировкой миграции соседей у записи нет.
func writeVersion(ctx context.Context, tx *sql.Tx, component string, version int) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_version WHERE component = ?`, component); err != nil {
		return fmt.Errorf("sqlite: запись версии схемы %s: %w", component, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_version (component, version) VALUES (?, ?)`, component, version); err != nil {
		return fmt.Errorf("sqlite: запись версии схемы %s: %w", component, err)
	}
	return nil
}

// NewerSchema — отказ «схема новее программы» в общем для драйверов виде.
func NewerSchema(component string, have, want int) error {
	return fmt.Errorf("схема %s версии %d, а программа знает версии до %d — база заведена более новой bsetup-pushd: %w",
		component, have, want, ErrSchemaNewer)
}
