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

// В режиме cluster presence.driver = "sql" принимает адрес сетевой СУБД в
// любой записи: схема в любом регистре, а MySQL ещё и через сокет
// go-sql-driver (…@unix(…)) или tcp(…). Такой адрес — разделяемое состояние,
// а не файл SQLite узла.
func TestClusterPresenceOnNetworkDatabaseInAnyNotation(t *testing.T) {
	for name, dsn := range map[string]string{
		"схема с заглавной":        "Postgres://push:pw@pg.internal/push",
		"схема заглавными":         "POSTGRESQL://push:pw@pg.internal/push",
		"MySQL с заглавными":       "MySQL://push:pw@my.internal/push",
		"MySQL через сокет":        "push:pw@unix(/run/mysqld/mysqld.sock)/push",
		"MySQL через tcp(…)":       "push:pw@tcp(my.internal:3306)/push",
		"PostgreSQL ключ=значение": "host=pg.internal port=5432 user=push password=pw dbname=push",
	} {
		t.Run(name, func(t *testing.T) {
			src := "[server]\nmode=\"cluster\"\n" + oneTenant + "[store]\ndsn=\"redis://h/0\"\n[bus]\ndsn=\"redis://h/0\"\n" +
				"[presence]\ndriver=\"sql\"\ndsn=\"" + dsn + "\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			assert.NoErrorf(t, err, "адрес %q — сетевая СУБД, а не файл SQLite узла", dsn)
		})
	}
}

// Форма ключ=значение libpq — поддерживаемый адрес PostgreSQL у всех трёх
// SQL-потребителей: наличие «ключ=» в начале строки важнее нотации
// go-sql-driver, чей пароль может содержать «@tcp(» или «@unix(». Проверка
// идёт до поиска «@tcp(»/«@unix(» (SQLDialect). Схема URL по-прежнему имеет
// приоритет: mysql:// с логином, начатым «имя=», остаётся MySQL.
func TestSQLDialectRecognizesPostgresKeyValue(t *testing.T) {
	cases := map[string]string{
		"ведущие пробелы":             "  host=db dbname=push",
		"пробелы вокруг «=»":          "Host = db dbname = push",
		"список узлов и портов":       "host=pg-a,pg-b port=5432,5432 dbname=push",
		"кавычки и обратная косая":    `host=db password='it\'s a\\b' dbname=push`,
		"пароль с «@tcp(»":            "host=db user=push password=a@tcp(h:3306) dbname=push",
		"пароль с «@unix(»":           "host=db user=push password=a@unix(/run/x) dbname=push",
		"логин MySQL, начатый «имя=»": "user=push:pw@tcp(db:3306)/push",
		"mysql:// важнее формы":       "mysql://user=push:pw@db:3306/push",
		"SQLite путь":                 "/var/lib/bsetup-pushd/store.db",
		"SQLite URI":                  "file:./data/store.db",
		"файл с «=» в имени":          "./dbname=archive",
		"имя файла стало DSN":         "dbname=archive",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			want := DriverPostgres
			switch name {
			case "mysql:// важнее формы":
				want = DriverMySQL
			case "SQLite путь", "SQLite URI", "файл с «=» в имени":
				want = DriverSQLite
			}

			assert.Equalf(t, want, SQLDialect(dsn), "диалект строки %q", dsn)
		})
	}
}

// Форма ключ=значение проходит проверку конфигурации у presence.driver = "sql"
// и tenants.dsn: прежний отказ считал её файлом SQLite (NFR-22).
func TestPostgresKeyValueIsAcceptedForPresenceAndTenants(t *testing.T) {
	const kv = "host=db port=5432 user=push password=s3cret dbname=push"
	for name, src := range map[string]string{
		"presence": "[server]\nmode=\"single\"\n" + oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n" +
			"[bus]\ndriver=\"local\"\n[presence]\ndriver=\"sql\"\ndsn=\"" + kv + "\"\n",
		"tenants": "[server]\nmode=\"single\"\n" + oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n" +
			"[bus]\ndriver=\"local\"\n[presence]\ndriver=\"memory\"\n" +
			"[tenants]\nsource=\"both\"\ndsn=\"" + kv + "\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(src), noEnv)

			assert.NoErrorf(t, err, "адрес PostgreSQL в форме ключ=значение — не файл SQLite")
		})
	}
}

// Правила границы пароля действуют на схему в любом регистре: драйвер
// приводит её к строчной и отдаёт разборщику, у которого граница пароля в
// такой строке не та, что видит url.Parse (NFR-22). Правила — в dsn.go.
func TestPasswordBoundaryRulesIgnoreSchemeCase(t *testing.T) {
	cases := map[string]string{
		"два «@» у Postgres://":    "[store]\ndriver=\"postgres\"\ndsn=\"Postgres://u:s3cret@x@h/db\"\n",
		"«@» в пути у POSTGRES://": "[store]\ndriver=\"postgres\"\ndsn=\"POSTGRES://u:/s3cret@h/db\"\n",
		"«@» в пути у MySQL://":    "[store]\ndriver=\"mysql\"\ndsn=\"MySQL://u:/s3cret@h/db\"\n",
		"«@» в пути у Redis://":    "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"Redis://:/s3cret@h/0\"\n",
		"битый URL у Rediss://":    "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"Rediss://:s3cret%zz@h/0\"\n",
		"«@» в пути у Sentinel": "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\n" +
			"dsn=\"redis+sentinel://:/s3cret@h/0?master_name=m\"\n",
		"битый URL у Sentinel": "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\n" +
			"dsn=\"Rediss+Sentinel://:s3cret%zz@h/0?master_name=m\"\n",
		"«@» в пути у Cluster": "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\n" +
			"dsn=\"Redis+Cluster://:/s3cret@h\"\n",
	}
	for name, section := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(oneTenant+section), noEnv)

			require.Errorf(t, err, "%s: строка с неизвестной границей пароля обязана отвергаться", name)
			assert.Containsf(t, err.Error(), "не разобрана", "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
	assert.Equalf(t, Redacted, RedactDSN("Postgres://u:s3cret@x@h/db"),
		"строка PostgreSQL с двумя «@» скрывается целиком и при заглавной схеме")
}

// Строка подключения к СУБД там, где её открыл бы драйвер SQLite, отвергается
// при старте: SQLite молча открыл бы её как путь к файлу, и строка вместе с
// паролем стала бы каталогами и файлом на диске. Отказ называет форму строки:
// адрес со схемой, ключ=значение libpq, нотация go-sql-driver или учётные
// данные «пользователь:пароль@» в начале. URI самого SQLite (file:) и путь с
// «@» в имени каталога принимаются.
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
		"presence.driver = sql с учётными данными без адреса": {
			src:  single + "[presence]\ndriver=\"sql\"\ndsn=\"push:s3cret@/push\"\n",
			key:  "presence.dsn",
			form: "«пользователь:пароль@»",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(oneTenant+c.src), noEnv)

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
		_, _, err := Parse([]byte(oneTenant+"[store]\ndriver=\"sqlite\"\ndsn=\""+path+"\"\n"), noEnv)
		assert.NoErrorf(t, err, "%q — путь SQLite, а не строка подключения к СУБД", path)
	}
}
