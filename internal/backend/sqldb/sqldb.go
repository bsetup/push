// Package sqldb — драйверы портов Store и Presence поверх database/sql: MySQL
// через github.com/go-sql-driver/mysql, PostgreSQL через pgx/v5/stdlib
// (docs/development/layout.md §3). Имя драйвера в конфигурации — это ключ таблицы
// фабрик, а не имя пакета: mysql и postgres живут здесь вдвоём, различаясь
// диалектом SQL.
//
// Порт Store обслуживают только MySQL и PostgreSQL: хранилище на файле SQLite
// — это отдельный драйвер store.driver = "sqlite" (internal/backend/sqlite),
// и заводить ему вторую схему здесь значило бы держать два описания
// одной таблицы. Порт Presence обслуживают все три диалекта: собственных
// таблиц присутствия у пакета sqlite нет (site/content/docs/configuration/params.md).
package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"bsetup-push/internal/config"
)

// Имена диалектов — значения store.driver в конфигурации: фабрика передаёт имя
// в StoreOptions.Driver как есть, а dialectByName узнаёт его по этим
// константам. Для mysql и postgres совпадение проверяет
// TestStoreFactoriesWithLiveServices (internal/app, тег backends).
const (
	DriverMySQL    = "mysql"
	DriverPostgres = "postgres"
	DriverSQLite   = "sqlite"
)

// DB — подключение вместе с диалектом. database/sql диалекта не знает, а
// запрос обязан быть записан на диалекте своей СУБД: "?" у MySQL, "$1" у
// PostgreSQL.
type DB struct {
	*sql.DB

	d    *dialect
	pool Pool
}

// op ограничивает одну операцию порта сроком store.op_timeout (у присутствия
// presence.op_timeout): без срока зависшая СУБД держала бы горутину издателя
// бесконечно.
func (db *DB) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, db.pool.OpTimeout)
}

// Dialect определяет диалект по строке подключения (site/content/docs/configuration/dsn.md).
// Схемы postgres:// и postgresql:// и форма ключ=значение libpq дают
// PostgreSQL; mysql:// и вид user:pass@tcp(...) или user:pass@unix(...) —
// MySQL, остальное считается путём к файлу SQLite; схема читается в любом
// регистре. Нужен там, где имя драйвера в конфигурации одно на все диалекты:
// presence.driver = "sql" и tenants.dsn. Правило живёт в config.SQLDialect:
// валидатор проверяет по нему же, файл ли это, и вторая копия правила
// разошлась бы с первой.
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

// Open открывает подключение к СУБД названного диалекта и проверяет его
// пингом. Им пользуется источник арендаторов (internal/app): процесс, не
// знающий половины порталов, отвечал бы им 4036 без объяснений, поэтому
// недоступная база арендаторов — отказ при старте. Хранилище и присутствие
// собираются без проверки связи (gate.go, ADR-0035). Границы пула — pool;
// нулевые поля означают умолчания.
//
// Строка подключения в текст ошибки не попадает: в ней пароль (NFR-22).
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

// openPool собирает пул без проверки связи. Строка подключения разбирается
// здесь, и её ошибки — отказ сразу. Связь проверяет подготовка драйвера (gate):
// при сборке и далее, пока проверка не удастся.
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
