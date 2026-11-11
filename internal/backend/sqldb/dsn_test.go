package sqldb

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Отказ разбора строки подключения PostgreSQL называет то, что на самом деле
// не так, и не цитирует пароль (NFR-22). Строку, которая не разобралась,
// отредактировать нельзя — её отказ постоянный, но свой у каждой формы: у URL
// подсказка про экранирование, у ключ=значение — про кавычки. Строка, которая
// разобралась, а отвергнут её параметр (sslmode, connect_timeout), получает
// причину pgx без самой строки: подсказка про экранирование пароля там только
// сбивала бы (отложено шагом 17).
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

// Схема адреса регистра не различает (RFC 3986 §3.1): Postgres:// — тот же
// адрес PostgreSQL, что postgres://. Раньше Dialect сравнивал её с учётом
// регистра и отдавал такой адрес драйверу SQLite как путь к файлу (СК-304).
// Ведущий пробел в ключе таблицы — тоже предмет проверки: адрес из файла
// бывает с ним.
func TestDialectIgnoresSchemeCase(t *testing.T) {
	cases := map[string]string{
		"Postgres://u:pw@h/db":           DriverPostgres,
		"POSTGRESQL://u:pw@h/db":         DriverPostgres,
		" postgres://u:pw@h/db":          DriverPostgres, //nolint:gocritic // mapKey: ведущий пробел — предмет проверки
		"MySQL://u:pw@h/db":              DriverMySQL,
		"u:pw@unix(/run/mysqld.sock)/db": DriverMySQL,
		"u:pw@tcp(h:3306)/db":            DriverMySQL,
		"/var/lib/bsetup-pushd/p.db":     DriverSQLite,
		"file:///var/lib/p.db":           DriverSQLite,
	}
	for dsn, want := range cases {
		assert.Equalf(t, want, Dialect(dsn), "диалект строки %q", dsn)
	}
}

// Адрес со схемой в другом регистре доходит до разборщика драйвера как URL:
// pgx узнаёт URL только по строчной схеме, go-sql-driver — только свою нотацию.
// Раньше pgx разбирал Postgres:// как ключ=значение и отказывал непонятной
// причиной, а go-sql-driver принимал «MySQL» за имя пользователя.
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

// Присутствие на адресе Postgres:// не заводит файлов: раньше драйвер SQLite
// открывал его как путь и создавал в рабочем каталоге каталоги
// «Postgres:/push:<пароль>@…» (СК-304).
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
