package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

// dialect — всё, чем диалекты СУБД отличаются в этом драйвере: имя драйвера
// database/sql и приведение строки подключения, плейсхолдеры, имя функции
// «наибольшее из двух», выражение часов сервера, UPDATE ... RETURNING, формы
// «вставить, если строки ещё нет» и «вставить или обновить», DDL, блокировка
// миграции и узнавание отказа по правам. Остальное в запросах общее, поэтому
// тексты запросов живут рядом с кодом, который их исполняет, а не в трёх
// копиях.
type dialect struct {
	// name — имя диалекта: то же, что store.driver в конфигурации.
	name string
	// driver — имя, под которым драйвер зарегистрирован в database/sql.
	driver string

	// bind переводит "?" в плейсхолдеры диалекта.
	bind func(query string) string
	// normalize приводит строку подключения к виду, понятному драйверу.
	normalize func(dsn string) (string, error)

	// greatest — функция «наибольшее из двух»: у SQLite она называется иначе.
	greatest string
	// clock — выражение «текущее время сервера в секундах». Часы для mid берутся
	// у сервера, а не у вызывающего инстанса (ADR-0002).
	clock string
	// returning — умеет ли диалект UPDATE ... RETURNING. Без него значение
	// приходится читать вторым запросом в той же транзакции.
	returning bool

	// ignore — хвост INSERT, означающий «пропустить, если строка уже есть».
	// В MySQL это не INSERT IGNORE: тот глушит заодно и усечение строки, а
	// молчаливое усечение идентификатора арендатора склеило бы два арендатора
	// в один ключ (FR-43). Холостое присваивание ключевой колонки такого
	// побочного действия не имеет.
	ignore func(keyColumn string) string
	// renewExpiry — хвост INSERT, означающий «вставить или продлить срок».
	// Срок у всех строк одного вызова общий, поэтому MySQL обходится обычным
	// плейсхолдером вместо устаревшего VALUES(col); repeatsExpiry говорит,
	// что этот плейсхолдер придётся наполнить тем же значением второй раз.
	renewExpiry    string
	repeatsExpiry  bool
	replaceProcess string
	repeatsProcess bool
	// touchChannel — хвост многострочного INSERT партии в реестр активности
	// каналов: «вставить или поднять last_mid до наибольшего». Значение новой
	// строки называется по имени, а не плейсхолдером.
	touchChannel string

	// Миграции по группам таблиц (ADR-0034): шаг i переводит схему из
	// версии i в i+1. Пустая группа означает «этот диалект такой таблицы не
	// обслуживает».
	storeSteps    [][]string
	presenceSteps [][]string
	tenantSteps   [][]string

	// versionSchema — таблица версий схемы; exclusive исполняет миграцию под
	// блокировкой диалекта; denied узнаёт отказ DDL по правам.
	versionSchema string
	exclusive     func(ctx context.Context, db *sql.DB, f func(conn) error) error
	denied        func(err error) bool
}

func dialectByName(name string) (*dialect, error) {
	switch name {
	case DriverMySQL:
		return &mysqlDialect, nil
	case DriverPostgres:
		return &postgresDialect, nil
	case DriverSQLite:
		return &sqliteDialect, nil
	default:
		return nil, fmt.Errorf("sqldb: неизвестный диалект %q", name)
	}
}

var mysqlDialect = dialect{
	name:      DriverMySQL,
	driver:    "mysql",
	bind:      func(query string) string { return query },
	normalize: mysqlDSN,
	greatest:  "GREATEST",
	clock:     "UNIX_TIMESTAMP()",
	returning: false,
	ignore: func(keyColumn string) string {
		return " ON DUPLICATE KEY UPDATE " + keyColumn + " = " + keyColumn
	},
	renewExpiry:    " ON DUPLICATE KEY UPDATE expires_at = ?",
	repeatsExpiry:  true,
	replaceProcess: " ON DUPLICATE KEY UPDATE at = ?, stats = ?",
	repeatsProcess: true,
	// Псевдоним новой строки (AS new) — с MySQL 8.0.19; функция VALUES() в
	// этом месте устарела с 8.0.20.
	touchChannel: " AS new ON DUPLICATE KEY UPDATE " +
		"last_mid = GREATEST(channel_activity.last_mid, new.last_mid)",
	storeSteps:    [][]string{mysqlStoreSchema},
	presenceSteps: [][]string{mysqlPresenceSchema},
	tenantSteps:   [][]string{mysqlTenantSchema},
	versionSchema: mysqlVersionSchema,
	exclusive:     mysqlExclusive,
	denied:        mysqlDenied,
}

var postgresDialect = dialect{
	name:      DriverPostgres,
	driver:    "pgx",
	bind:      bindDollar,
	normalize: postgresDSN,
	greatest:  "GREATEST",
	// floor, а не одно приведение: CAST к целому округляет, и mid во второй
	// половине секунды получал бы секунду из будущего.
	clock:     "CAST(floor(EXTRACT(EPOCH FROM now())) AS BIGINT)",
	returning: true,
	ignore:    func(string) string { return " ON CONFLICT DO NOTHING" },
	renewExpiry: " ON CONFLICT (tenant, kind, channel) DO UPDATE SET " +
		"expires_at = EXCLUDED.expires_at",
	replaceProcess: " ON CONFLICT (uid) DO UPDATE SET at = EXCLUDED.at, stats = EXCLUDED.stats",
	touchChannel: " ON CONFLICT (tenant, public, channel) DO UPDATE SET " +
		"last_mid = GREATEST(channel_activity.last_mid, EXCLUDED.last_mid)",
	storeSteps:    [][]string{postgresStoreSchema},
	presenceSteps: [][]string{postgresPresenceSchema},
	tenantSteps:   [][]string{postgresTenantSchema},
	versionSchema: postgresVersionSchema,
	exclusive:     postgresExclusive,
	denied:        postgresDenied,
}

// sqliteDialect обслуживает только присутствие: историю сообщений на файле
// SQLite ведёт отдельный драйвер (internal/backend/sqlite), таблицу арендаторов
// — он же.
var sqliteDialect = dialect{
	name:      DriverSQLite,
	driver:    "sqlite",
	bind:      func(query string) string { return query },
	normalize: func(dsn string) (string, error) { return dsn, nil },
	greatest:  "max",
	clock:     "CAST(strftime('%s', 'now') AS INTEGER)",
	returning: true,
	ignore:    func(string) string { return " ON CONFLICT DO NOTHING" },
	renewExpiry: " ON CONFLICT (tenant, kind, channel) DO UPDATE SET " +
		"expires_at = excluded.expires_at",
	replaceProcess: " ON CONFLICT (uid) DO UPDATE SET at = excluded.at, stats = excluded.stats",
	presenceSteps:  [][]string{sqlitePresenceSchema},
}

// mysqlDenied узнаёт отказ по правам: 1142 — нет права на команду над
// таблицей (CREATE), 1044 — нет доступа к базе.
func mysqlDenied(err error) bool {
	var my *gomysql.MySQLError
	return errors.As(err, &my) && (my.Number == 1142 || my.Number == 1044)
}

// postgresDenied узнаёт отказ по правам: SQLSTATE 42501 insufficient_privilege.
func postgresDenied(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42501"
}

// bindDollar переводит "?" в нумерованные плейсхолдеры PostgreSQL. Запросы
// пишутся в одной нотации и переводятся на входе: две редакции каждого запроса
// разъезжались бы при первой же правке. Строковых литералов в запросах нет,
// значения уходят аргументами, поэтому знак вопроса всегда плейсхолдер.
func bindDollar(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 8)

	n := 0
	for _, r := range query {
		if r != '?' {
			b.WriteRune(r)
			continue
		}
		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}
