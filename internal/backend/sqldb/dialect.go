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

type dialect struct {
	name string

	driver string

	bind func(query string) string

	normalize func(dsn string) (string, error)

	greatest string

	clock string

	returning bool

	// ignore не использует INSERT IGNORE: он подавляет и ошибки усечения,
	// что могло бы объединить идентификаторы арендаторов (FR-43).
	ignore func(keyColumn string) string
	// renewExpiry использует повторный параметр вместо устаревшего VALUES(col);
	// repeatsExpiry указывает добавить тот же срок ещё раз.
	renewExpiry    string
	repeatsExpiry  bool
	replaceProcess string
	repeatsProcess bool

	touchChannel string

	// Пустая группа миграций означает, что диалект не обслуживает эту таблицу.
	storeSteps    [][]string
	presenceSteps [][]string
	tenantSteps   [][]string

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
	// AS new доступен с MySQL 8.0.19; VALUES() устарел с 8.0.20.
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
	// PostgreSQL CAST округляет; floor не даёт mid секунду из будущего.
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

func mysqlDenied(err error) bool {
	var my *gomysql.MySQLError
	return errors.As(err, &my) && (my.Number == 1142 || my.Number == 1044)
}

func postgresDenied(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42501"
}

// В запросах нет строковых литералов: каждый ? — плейсхолдер.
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
