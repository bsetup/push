// Package sqldb — драйверы портов Store и Presence поверх database/sql: MySQL
// через github.com/go-sql-driver/mysql, PostgreSQL через pgx/v5/stdlib
// (docs/development.md §3). Имя драйвера в конфигурации — это ключ таблицы
// фабрик, а не имя пакета: mysql и postgres живут здесь вдвоём, различаясь
// диалектом SQL, а не кодом.
//
// Порт Store обслуживают только MySQL и PostgreSQL: хранилище на файле SQLite
// — это отдельный драйвер store.driver = "sqlite" (internal/backend/sqlite,
// шаг 4), и заводить ему вторую схему здесь значило бы держать два описания
// одной таблицы. Порт Presence обслуживают все три диалекта: собственных
// таблиц присутствия у пакета sqlite нет (docs/configuration.md §5).
package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Имена диалектов. Совпадают со значениями store.driver в конфигурации, но
// объявлены здесь: драйвер о пакете config не знает (NFR-08), а совпадение
// множеств держит тест инварианта NFR-09 в internal/app.
const (
	DriverMySQL    = "mysql"
	DriverPostgres = "postgres"
	DriverSQLite   = "sqlite"
)

// DB — подключение вместе с диалектом. Диалект нужен всем запросам, а
// database/sql его не хранит: одно и то же *sql.DB отвечает и на "?" MySQL, и
// на "$1" PostgreSQL — но только своим.
type DB struct {
	*sql.DB

	d    *dialect
	pool Pool
}

// op ограничивает одну операцию порта сроком store.op_timeout (или
// presence.op_timeout): зависшая СУБД обязана давать отказ, а не держать
// горутину издателя без срока.
func (db *DB) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, db.pool.OpTimeout)
}

// Dialect определяет диалект по строке подключения (docs/configuration.md §5):
// postgres:// — PostgreSQL, mysql:// или вид user:pass@tcp(...) — MySQL, иначе
// — путь к файлу SQLite. Нужен там, где имя драйвера в конфигурации одно на
// все диалекты: presence.driver = "sql" и tenants.dsn.
func Dialect(dsn string) string {
	switch trimmed := strings.TrimSpace(dsn); {
	case strings.HasPrefix(trimmed, "postgres://"), strings.HasPrefix(trimmed, "postgresql://"):
		return DriverPostgres
	case strings.HasPrefix(trimmed, "mysql://"),
		strings.Contains(trimmed, "@tcp("), strings.Contains(trimmed, "@unix("):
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
// Строка подключения в текст ошибки не попадает ни разу: в ней пароль (NFR-22).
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

// openPool собирает пул без проверки связи: строка подключения разбирается
// здесь, и её ошибки — отказ немедленно, а связь проверит подготовка драйвера
// (gate) — при сборке и потом, пока она не удастся.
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
