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
	"errors"
	"fmt"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql" // драйвер database/sql под именем "mysql"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // драйвер database/sql под именем "pgx"

	"bsetup-push/internal/backend/sqlite"
)

// Имена диалектов. Совпадают со значениями store.driver в конфигурации, но
// объявлены здесь: драйвер о пакете config не знает (NFR-08), а совпадение
// множеств держит тест инварианта NFR-09 в internal/app.
const (
	DriverMySQL    = "mysql"
	DriverPostgres = "postgres"
	DriverSQLite   = "sqlite"
)

// Пул соединений. Верхней границы у него нет: ключа конфигурации под неё не
// заведено, а произвольное число здесь было бы хуже отсутствия — оно
// ограничивало бы пропускную способность на глаз. Простаивающие соединения при
// этом не держатся вечно: СУБД рвёт их по своему таймауту, и живой пул из
// мёртвых соединений давал бы отказ на первой же операции после затишья.
const (
	maxIdleConns    = 10
	connMaxIdleTime = 5 * time.Minute
)

// DB — подключение вместе с диалектом. Диалект нужен всем запросам, а
// database/sql его не хранит: одно и то же *sql.DB отвечает и на "?" MySQL, и
// на "$1" PostgreSQL — но только своим.
type DB struct {
	*sql.DB

	d *dialect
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
// пингом: конфигурация, указывающая на недоступную базу, неработоспособна
// целиком, и узнать об этом эксплуатант обязан при старте.
//
// Строка подключения в текст ошибки не попадает ни разу: в ней пароль (NFR-22).
func Open(ctx context.Context, driver, dsn string) (*DB, error) {
	d, err := dialectByName(driver)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("sqldb: пустая строка подключения для драйвера %q", driver)
	}

	if d.name == DriverSQLite {
		// Параметры, без которых SQLite ведёт себя неверно под нагрузкой (WAL,
		// busy_timeout, immediate-транзакции), подставляет драйвер sqlite —
		// второго описания у них быть не должно.
		db, openErr := sqlite.Open(ctx, dsn)
		if openErr != nil {
			return nil, openErr
		}
		return &DB{DB: db, d: d}, nil
	}

	target, err := d.normalize(dsn)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(d.driver, target)
	if err != nil {
		return nil, fmt.Errorf("sqldb: открытие базы (%s): %w", driver, err)
	}
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxIdleTime(connMaxIdleTime)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		// pgx разбирает строку подключения сам и только при первом
		// подключении, а его отказ разбора цитирует фрагменты строки — тот
		// же хвост пароля с «?», что и в параметрах (аудит П3-10). Сам pgx
		// признаёт: гарантию даёт только постоянный текст.
		var unparsed *pgconn.ParseConfigError
		if errors.As(err, &unparsed) {
			return nil, errUnparsedDSN(driver)
		}
		return nil, fmt.Errorf("sqldb: база недоступна (%s): %w", driver, err)
	}
	return &DB{DB: db, d: d}, nil
}

// migrate применяет схему. Все выражения идемпотентны (IF NOT EXISTS), поэтому
// открытие существующей базы ничего не меняет, а отдельная таблица версий не
// нужна до первой несовместимой правки схемы.
func migrate(ctx context.Context, db *DB, schema []string) error {
	for _, stmt := range schema {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sqldb: применение схемы (%s): %w", db.d.name, err)
		}
	}
	return nil
}
