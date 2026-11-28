package sqldb

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Отказ разбора строки подключения PostgreSQL называет причину и не цитирует
// пароль (NFR-22). У строки, которая не разобралась, отказ постоянный, но свой
// у каждой формы: у URL подсказка про экранирование, у ключ=значение про
// кавычки. Если строка разобралась, а параметр (sslmode, connect_timeout)
// отвергнут, отказ несёт причину pgx без строки: подсказка про экранирование
// пароля там сбивала бы (см. postgresRefusal).
func TestPostgresDSNRefusalNamesItsCause(t *testing.T) {
	cases := map[string]struct {
		dsn  string
		want []string
	}{
		"URL не разобран": {
			dsn:  "postgres://u:s3cr%zzet@h/db",
			want: []string{"URL", "%2F %3F %23 %40 %25"},
		},
		"ключ=значение с незакрытой кавычкой": {
			dsn:  "host=h user=u password='s3cret dbname=d",
			want: []string{"ключ=значение", "одинарных кавычках"},
		},
		"sslmode в форме ключ=значение": {
			dsn:  "host=h user=u password=s3cret dbname=d sslmode=requir",
			want: []string{"параметр отвергнут", "sslmode is invalid"},
		},
		"sslmode в URL": {
			dsn:  "postgres://u:s3cret@h/db?sslmode=requir",
			want: []string{"параметр отвергнут", "sslmode is invalid"},
		},
		"connect_timeout в URL": {
			dsn:  "postgres://u:s3cret@h/db?connect_timeout=долго",
			want: []string{"параметр отвергнут", "connect_timeout"},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Open(t.Context(), DriverPostgres, c.dsn, Pool{})

			require.Errorf(t, err, "%s: строка обязана отвергаться до подключения", name)
			for _, want := range c.want {
				assert.Containsf(t, err.Error(), want, "отказ обязан называть причину %q: %v", want, err)
			}
			assert.NotContainsf(t, err.Error(), "s3cr", "отказ не цитирует пароль: %v", err)
		})
	}
}

// Схема адреса не зависит от регистра (RFC 3986 §3.1): Dialect читает
// Postgres:// как адрес PostgreSQL, а не как путь к файлу SQLite. Ведущий
// пробел в ключе таблицы тоже проверяется: адрес из файла бывает с ним.
func TestDialectIgnoresSchemeCase(t *testing.T) {
	cases := map[string]string{
		"Postgres://u:pw@h/db":           DriverPostgres,
		"POSTGRESQL://u:pw@h/db":         DriverPostgres,
		" postgres://u:pw@h/db":          DriverPostgres, //nolint:gocritic // mapKey: ведущий пробел — предмет проверки
		"MySQL://u:pw@h/db":              DriverMySQL,
		"u:pw@unix(/run/mysqld.sock)/db": DriverMySQL,
		"u:pw@tcp(h:3306)/db":            DriverMySQL,
		"host=h port=5432 dbname=d":      DriverPostgres,
		"  host=h dbname=d":              DriverPostgres, //nolint:gocritic // mapKey: ведущий пробел — предмет проверки
		"host=h password=a@tcp(h:3306)":  DriverPostgres,
		"user=push:pw@tcp(h:3306)/db":    DriverPostgres,
		"mysql://user=push:pw@h/db":      DriverMySQL,
		"/var/lib/bsetup-pushd/p.db":     DriverSQLite,
		"file:///var/lib/p.db":           DriverSQLite,
	}
	for dsn, want := range cases {
		assert.Equalf(t, want, Dialect(dsn), "диалект строки %q", dsn)
	}
}

// Адрес со схемой в другом регистре доходит до разборщика драйвера как URL:
// pgx узнаёт URL только по строчной схеме, а go-sql-driver знает только свою
// нотацию, поэтому sqldb приводит адрес к виду, который разбирает библиотека
// (см. mysqlDSN, postgresDSN).
func TestUppercaseSchemeReachesDriverAsURL(t *testing.T) {
	_, err := Open(t.Context(), DriverPostgres, "Postgres://u:s3cret@h/db?sslmode=requir", Pool{})
	require.Errorf(t, err, "sslmode=requir обязан отвергаться")
	assert.Containsf(t, err.Error(), "параметр отвергнут", "pgx разобрал строку как URL: %v", err)
	assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)

	_, err = Open(t.Context(), DriverMySQL, "MySQL://u:s3cret@127.0.0.1:1/db", Pool{OpTimeout: time.Second})
	require.Errorf(t, err, "на 127.0.0.1:1 СУБД нет")
	assert.Containsf(
		t,
		err.Error(),
		"база недоступна",
		"go-sql-driver получил адрес tcp(127.0.0.1:1) и подключался: %v",
		err,
	)
	assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
}

// Драйвер Presence на адресе Postgres:// не создаёт файлов: адрес не
// открывается как путь к файлу SQLite, иначе в рабочем каталоге появились бы
// каталоги «Postgres:/push:<пароль>@…».
func TestPresenceOnUppercaseSchemeCreatesNoFiles(t *testing.T) {
	t.Chdir(t.TempDir())

	p, err := NewPresence(t.Context(), PresenceOptions{
		DSN:       "Postgres://push:s3cret@127.0.0.1:1/push",
		OpTimeout: time.Second,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err == nil {
		t.Cleanup(func() { _ = p.Close() })
	}

	entries, rerr := os.ReadDir(".")
	require.NoErrorf(t, rerr, "чтение рабочего каталога")
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Emptyf(t, names, "адрес PostgreSQL открыт как путь к файлу SQLite (err = %v)", err)
}

// Форма ключ=значение — адрес PostgreSQL, а не имя файла: драйвер Presence не
// создаёт в рабочем каталоге каталогов «host=…» и файла с паролем в имени.
func TestPresenceOnPostgresKeyValueCreatesNoFiles(t *testing.T) {
	t.Chdir(t.TempDir())

	p, err := NewPresence(t.Context(), PresenceOptions{
		DSN:       "host=127.0.0.1 port=1 user=push password='s3cret' dbname=push sslmode=disable",
		OpTimeout: time.Second,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err == nil {
		t.Cleanup(func() { _ = p.Close() })
	}

	entries, rerr := os.ReadDir(".")
	require.NoErrorf(t, rerr, "чтение рабочего каталога")
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Emptyf(t, names, "адрес PostgreSQL в форме ключ=значение открыт как путь к файлу SQLite (err = %v)", err)
}

// В значении ключа формы ключ=значение бывает «://» и «@/»: sslrootcert —
// file:///ca.pem, пароль — a@/b. Строка не URL, и ранний выход postgresDSN не
// должен считать её URL-адресом: pgx разбирает её сам и отказывает по
// параметру TLS, а не по границе пароля.
func TestPostgresKeyValueWithURLValueReachesDriver(t *testing.T) {
	_, err := Open(t.Context(), DriverPostgres,
		"host=h user=u password='a@/s3cret' dbname=d sslrootcert=file:///ca.pem sslmode=requir", Pool{})

	require.Errorf(t, err, "параметр TLS обязан отвергаться")
	assert.Containsf(t, err.Error(), "параметр отвергнут", "pgx разобрал строку как ключ=значение: %v", err)
	assert.Containsf(t, err.Error(), "ca.pem", "значение sslrootcert доехало до pgx путём, а не обрезком URL: %v", err)
	assert.NotContainsf(t, err.Error(), "записываются как", "это не отказ о границе пароля URL: %v", err)
	assert.NotContainsf(t, err.Error(), "a@/s3cret", "отказ не цитирует пароль: %v", err)
}
