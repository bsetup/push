package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Схема адреса регистра не различает (RFC 3986 §3.1): Postgres:// — тот же
// адрес, что postgres://. Ключ=значение libpq и нотация go-sql-driver схемы
// не имеют, даже если «://» встречается в значении ключа.
func TestDSNSchemeIgnoresCase(t *testing.T) {
	cases := map[string]string{
		"postgres://u:pw@h/db":                          "postgres",
		"Postgres://u:pw@h/db":                          "postgres",
		"POSTGRESQL://u:pw@h/db":                        "postgresql",
		"MySQL://u:pw@h/db":                             "mysql",
		"Rediss://:pw@h:6380/0":                         "rediss",
		"file:///var/lib/bsetup-pushd/store.db":         "file",
		"host=h password=pw sslrootcert=file:///ca.pem": "",
		"u:pw@tcp(h:3306)/db":                           "",
		"/var/lib/bsetup-pushd/store.db":                "",
		"1pg://u:pw@h/db":                               "",
		"://u:pw@h/db":                                  "",
		"":                                              "",
	}
	for dsn, want := range cases {
		assert.Equalf(t, want, DSNScheme(dsn), "схема строки %q", dsn)
	}
}

// Диалект presence.driver = "sql" и tenants.dsn узнаётся по схеме в любом
// регистре, а MySQL — и по сокету go-sql-driver (…@unix(…)): адрес сетевой
// СУБД в режиме cluster — разделяемое состояние, а не файл узла. Раньше
// валидатор сравнивал схему с учётом регистра и не знал @unix( — и отказывал,
// называя такой адрес «путём к файлу» (СК-304, СК-421).
func TestClusterPresenceOnNetworkDatabaseInAnyNotation(t *testing.T) {
	for name, dsn := range map[string]string{
		"схема с заглавной":  "Postgres://push:pw@pg.internal/push",
		"схема заглавными":   "POSTGRESQL://push:pw@pg.internal/push",
		"MySQL с заглавными": "MySQL://push:pw@my.internal/push",
		"MySQL через сокет":  "push:pw@unix(/run/mysqld/mysqld.sock)/push",
		"MySQL через tcp(…)": "push:pw@tcp(my.internal:3306)/push",
	} {
		t.Run(name, func(t *testing.T) {
			src := "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n[store]\ndsn=\"redis://h/0\"\n[bus]\ndsn=\"redis://h/0\"\n" +
				"[presence]\ndriver=\"sql\"\ndsn=\"" + dsn + "\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			assert.NoErrorf(t, err, "адрес %q — сетевая СУБД, а не файл SQLite узла", dsn)
		})
	}
}

// Правила границы пароля действуют на схему в любом регистре: драйвер
// приводит её к строчной и отдаёт разборщику, у которого граница пароля в
// такой строке не та, что видит url.Parse (NFR-22). Раньше Postgres:// и
// MySQL:// эти правила обходили, а RedactDSN печатал адрес хоста, которого
// pgx не увидел бы.
func TestPasswordBoundaryRulesIgnoreSchemeCase(t *testing.T) {
	cases := map[string]string{
		"два «@» у Postgres://":    "[store]\ndriver=\"postgres\"\ndsn=\"Postgres://u:s3cret@x@h/db\"\n",
		"«@» в пути у POSTGRES://": "[store]\ndriver=\"postgres\"\ndsn=\"POSTGRES://u:/s3cret@h/db\"\n",
		"«@» в пути у MySQL://":    "[store]\ndriver=\"mysql\"\ndsn=\"MySQL://u:/s3cret@h/db\"\n",
		"«@» в пути у Redis://":    "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"Redis://:/s3cret@h/0\"\n",
		"битый URL у Rediss://":    "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"Rediss://:s3cret%zz@h/0\"\n",
	}
	for name, section := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte("[security]\nkey=\"k\"\n"+section), noEnv)

			require.Errorf(t, err, "%s: строка с неизвестной границей пароля обязана отвергаться", name)
			assert.Containsf(t, err.Error(), "не разобрана", "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
	assert.Equalf(t, Redacted, RedactDSN("Postgres://u:s3cret@x@h/db"),
		"строка PostgreSQL с двумя «@» скрывается целиком и при заглавной схеме")
}

// Строка подключения к СУБД там, где её открыл бы драйвер SQLite, — отказ при
// старте: иначе SQLite молча открывал бы её как путь к файлу, и строка вместе
// с паролем становилась бы каталогами и файлом на диске (СК-304, рецензия
// волны 4). Формы: адрес со схемой, ключ=значение libpq, нотация go-sql-driver
// и учётные данные «пользователь:пароль@» в начале. URI самого SQLite (file:)
// и путь с «@» в имени каталога законны.
func TestURLIsNotOpenedAsSQLiteFile(t *testing.T) {
	const single = "[server]\nmode=\"single\"\n[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndsn=\"redis://h/0\"\n"
	cases := map[string]struct{ src, key, form string }{
		"store.driver = sqlite с адресом PostgreSQL": {
			src: "[store]\ndriver=\"sqlite\"\ndsn=\"postgres://u:s3cret@h/db\"\n", key: "store.dsn", form: "«postgres://»",
		},
		"presence.driver = sql с опечаткой в схеме": {
			src: "[store]\ndsn=\"/tmp/s.db\"\n[presence]\ndriver=\"sql\"\ndsn=\"Postgress://u:s3cret@h/db\"\n",
			key: "presence.dsn", form: "«postgress://»",
		},
		"tenants.dsn с неподдерживаемой СУБД": {
			src: "[store]\ndsn=\"/tmp/s.db\"\n[tenants]\nsource=\"both\"\ndsn=\"sqlserver://u:s3cret@h/db\"\n",
			key: "tenants.dsn", form: "«sqlserver://»",
		},
		"store без driver в нотации go-sql-driver": {
			src: "[store]\ndsn=\"push:s3cret@tcp(db:3306)/push\"\n", key: "store.dsn", form: "go-sql-driver",
		},
		"store.driver = sqlite с сокетом go-sql-driver": {
			src:  "[store]\ndriver=\"sqlite\"\ndsn=\"push:s3cret@unix(/run/mysqld.sock)/push\"\n",
			key:  "store.dsn",
			form: "store.driver = \"mysql\"",
		},
		"store с учётными данными без адреса": {
			src: "[store]\ndsn=\"push:s3cret@/push\"\n", key: "store.dsn", form: "«пользователь:пароль@»",
		},
		"store ключ=значение": {
			src: "[store]\ndsn=\"host=db user=push password=s3cret dbname=push\"\n", key: "store.dsn", form: "ключ=значение",
		},
		"presence.driver = sql ключ=значение": {
			src: single + "[presence]\ndriver=\"sql\"\ndsn=\"host=db user=push password=s3cret dbname=push\"\n",
			key: "presence.dsn", form: "ключ=значение",
		},
		"presence.driver = sql с учётными данными без адреса": {
			src:  single + "[presence]\ndriver=\"sql\"\ndsn=\"push:s3cret@/push\"\n",
			key:  "presence.dsn",
			form: "«пользователь:пароль@»",
		},
		"tenants.dsn ключ=значение": {
			src: "[store]\ndsn=\"/tmp/s.db\"\n[tenants]\nsource=\"sql\"\ndsn=\" host = db password=s3cret\"\n",
			key: "tenants.dsn", form: "ключ=значение",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte("[security]\nkey=\"k\"\n"+c.src), noEnv)

			require.Errorf(t, err, "%s: строка не открывается как путь к файлу", name)
			assert.Containsf(t, err.Error(), c.key, "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), c.form, "отказ называет форму строки: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}

	for _, path := range []string{
		"file:///tmp/s.db",
		"/var/lib/bsetup-pushd/user@host:1/s.db",
		"data/s.db?_pragma=busy_timeout(5000)",
	} {
		_, _, err := Parse([]byte("[security]\nkey=\"k\"\n[store]\ndriver=\"sqlite\"\ndsn=\""+path+"\"\n"), noEnv)
		assert.NoErrorf(t, err, "%q — путь SQLite, а не строка подключения к СУБД", path)
	}
}
