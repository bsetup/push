package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Строку подключения печатают подкоманды config и inspect, а в ней пароль СУБД
// (NFR-22). Форм у строки три: URL (redis, postgres, mysql://), ключ=значение
// PostgreSQL и собственная нотация mysql. Все выходят наружу без пароля, а
// строка с неизвестной границей пароля скрывается целиком.
func TestRedactDSNHidesPassword(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want string
	}{
		{"redis с пользователем", "redis://bs:s3cr3t@10.0.0.1:6379/0", "redis://bs:[скрыто]@10.0.0.1:6379/0"},
		{"redis без пользователя", "redis://:s3cr3t@10.0.0.1:6379/0", "redis://:[скрыто]@10.0.0.1:6379/0"},
		{"redis без пароля", "redis://10.0.0.1:6379/0", "redis://10.0.0.1:6379/0"},
		{"rediss с пользователем", "rediss://bs:s3cr3t@redis.internal:6380/0", "rediss://bs:[скрыто]@redis.internal:6380/0"},
		{"rediss без пользователя с параметром", "rediss://:s3cr3t@10.0.0.1:6380/0?client_name=bspush",
			"rediss://:[скрыто]@10.0.0.1:6380/0?client_name=bspush"},
		{
			"postgres с параметрами",
			"postgres://bs:s3cr3t@db:5432/push?sslmode=disable",
			"postgres://bs:[скрыто]@db:5432/push?sslmode=disable",
		},
		{
			"postgres multi-host с портами",
			"postgresql://u:secret@h1:5432,h2:5432/db",
			"postgresql://u:[скрыто]@h1:5432,h2:5432/db",
		},
		{
			"postgres multi-host без порта у второго",
			"postgresql://u:secret@h1:5432,h2/db",
			"[скрыто]",
		},
		{
			"postgres ключ=значение multi-host",
			"host=pg-a,pg-b port=5432,5432 user=u password=secret dbname=push",
			"host=pg-a,pg-b port=5432,5432 user=u password=[скрыто] dbname=push",
		},
		{
			"postgres с паролем в query",
			"postgres://db:5432/push?password=s3cr3t&sslmode=disable",
			"postgres://db:5432/push?password=[скрыто]&sslmode=disable",
		},
		{"mysql", "bs:s3cr3t@tcp(db:3306)/push?parseTime=true", "bs:[скрыто]@tcp(db:3306)/push?parseTime=true"},
		{"mysql с собакой в пароле", "bs:p@ss@tcp(db:3306)/push", "bs:[скрыто]@tcp(db:3306)/push"},
		{"mysql без пароля", "bs@tcp(db:3306)/push", "bs@tcp(db:3306)/push"},
		{
			"mysql с косой и вопросом в пароле",
			"bs:pa/ss?s3cr3t@tcp(db:3306)/push?parseTime=true",
			"bs:[скрыто]@tcp(db:3306)/push?parseTime=true",
		},
		{"mysql:// с паролем", "mysql://bs:s3cr3t@db:3306/push", "mysql://bs:[скрыто]@db:3306/push"},
		{
			"postgres ключ=значение",
			"host=db port=5432 user=bs password=s3cr3t dbname=push",
			"host=db port=5432 user=bs password=[скрыто] dbname=push",
		},
		{
			"postgres ключ=значение в кавычках",
			"host=db password='a b s3cr3t' dbname=push",
			"host=db password=[скрыто] dbname=push",
		},
		{
			"postgres ключ = значение с пробелами",
			"host=db password = s3cr3t dbname=push",
			"host=db password = [скрыто] dbname=push",
		},
		{
			"postgres кавычка с экранированием",
			`host=db password='it\'s s3cr3t' dbname=push`,
			"host=db password=[скрыто] dbname=push",
		},
		{"postgres незакрытая кавычка", "host=db password='s3cr3t dbname=push", "[скрыто]"},
		{"postgres URL с косой и вопросом в пароле", "postgres://bs:pa/ss?s3cr3t@db:5432/push", "[скрыто]"},
		{"redis с битым процентом в пароле", "redis://:pa%zzs3cr3t@db:6379/0", "[скрыто]"},
		{
			"Sentinel с паролями Redis и Sentinel",
			"redis+sentinel://bs:s3cr3t@s1:26379/0?master_name=bspush&sentinel_password=s3cr3t&addr=s2:26379",
			"redis+sentinel://bs:[скрыто]@s1:26379/0?master_name=bspush&sentinel_password=[скрыто]&addr=s2:26379",
		},
		{
			"Sentinel с TLS без пароля Redis",
			"rediss+sentinel://s1/0?sentinel_username=w&sentinel_password=s3cr3t&master_name=m",
			"rediss+sentinel://s1/0?sentinel_username=w&sentinel_password=[скрыто]&master_name=m",
		},
		{"Sentinel с паролем, начатым косой", "redis+sentinel://:/s3cr3t@s1/0?master_name=m", "[скрыто]"},
		{
			"«#» в пароле Sentinel",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=ab#s3cr3t",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=[скрыто]#[скрыто]",
		},
		{
			"«&» в пароле Sentinel",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=ab&s3cr3t",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=[скрыто]&[скрыто]",
		},
		{
			"«&» и «=» в пароле Sentinel",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=ab&s3cr3t=x&addr=s2:26379",
			"redis+sentinel://s1/0?master_name=m&sentinel_password=[скрыто]&[скрыто]&addr=s2:26379",
		},
		{
			"Cluster с паролем и узлами",
			"rediss+cluster://bs:s3cr3t@c1:6379?addr=c2:6379&client_name=bspush",
			"rediss+cluster://bs:[скрыто]@c1:6379?addr=c2:6379&client_name=bspush",
		},
		{
			"«&» в пароле Cluster",
			"redis+cluster://:ab@c1?addr=c2:6379&s3cr3t",
			"redis+cluster://:[скрыто]@c1?addr=c2:6379&[скрыто]",
		},
		{
			"параметр без «=» у postgres",
			"postgres://u@h/db?sslmode=disable&s3cr3t",
			"postgres://u@h/db?sslmode=disable&[скрыто]",
		},
		{"redis с паролем, начатым косой", "redis://:/s3cr3t@db:6379/0", "[скрыто]"},
		{"postgres с цифрами и решёткой в начале пароля", "postgres://bs:12#s3cr3t@db:5432/push", "[скрыто]"},
		{"учётные данные без схемы и не в нотации mysql", "bs:s3cr3t@db:3306/push", "[скрыто]"},
		{"путь к файлу sqlite", "/var/lib/bsetup-pushd/push.db", "/var/lib/bsetup-pushd/push.db"},
		{
			"sqlite с параметрами",
			"file:./data/push.db?_pragma=busy_timeout(5000)",
			"file:./data/push.db?_pragma=busy_timeout(5000)",
		},
		{"пустая строка", "", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := RedactDSN(c.dsn)

			assert.Equalf(t, c.want, got, "редакция %q", c.dsn)
			if strings.Contains(c.dsn, "s3cr3t") || strings.Contains(c.dsn, "p@ss@") {
				assert.NotContainsf(t, got, "s3cr3t", "пароль обязан исчезнуть из %q", got)
			}
		})
	}
}

// Адрес хранилища правят переменной окружения, а полная форма config печатает
// итог (FR-49), поэтому после редакции адрес остаётся читаемым: напечатанное —
// то, к чему процесс подключится, а не то, что записано в файле.
func TestRedactDSNKeepsAddressReadable(t *testing.T) {
	got := RedactDSN("redis://bs:s3cr3t@redis-01.internal:6379/3")

	require.Containsf(t, got, "redis-01.internal:6379/3", "адрес обязан остаться читаемым: %q", got)
}

// auditDSN — одна форма строки подключения из набора аудита: драйвер,
// строка и секрет, которого не должно быть в выводе.
type auditDSN struct{ driver, dsn, secret string }

// readAuditDSN читает формы DSN с паролем, собранные аудитом
// (testdata/hostile/dsn.txt): двадцать восемь строк, каждая — драйвер, строка и
// секрет через табуляцию.
func readAuditDSN(t *testing.T) []auditDSN {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "hostile", "dsn.txt"))
	require.NoErrorf(t, err, "набор форм DSN аудита обязан читаться")
	var out []auditDSN
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		require.Lenf(t, f, 3, "строка набора — драйвер, DSN и секрет через табуляцию: %q", line)
		out = append(out, auditDSN{driver: f[0], dsn: f[1], secret: f[2]})
	}
	require.Lenf(t, out, 28, "в наборе аудита двадцать восемь форм DSN")
	return out
}

// Ни одна из форм DSN, собранных аудитом, не выходит из RedactDSN с паролем:
// её печатает подкоманда config, а config зовётся из ExecStartPre юнита, и
// пароль ушёл бы в journald при каждом старте (NFR-22).
func TestRedactDSNHidesPasswordOfEveryAuditForm(t *testing.T) {
	for _, f := range readAuditDSN(t) {
		t.Run(f.driver+" "+f.secret, func(t *testing.T) {
			got := RedactDSN(f.dsn)

			assert.NotContainsf(t, got, f.secret, "пароль формы %s обязан исчезнуть из печати, получено %q", f.driver, got)
		})
	}
}

// Правило «@ вне учётных данных» живёт в config (шапка dsn.go) и одно на
// RedactDSN и драйверы redis и sqldb: пароль, начатый «/», «?» или «#»,
// url.Parse читает как порт и путь, query или фрагмент, и граница пароля в
// такой строке неизвестна.
func TestAtOutsideUserinfo(t *testing.T) {
	for dsn, want := range map[string]bool{
		"redis://:/s3cret@host:6379/0":     true,
		"mysql://u:?s3cret@h:3306/db":      true,
		"postgres://u:#s3cret@h/db":        true,
		"postgres://u:12/s3cret@h:5432/db": true,
		"redis://u:s3cret@host:6379/0":     false,
		"postgres://u:s%2F3cret@h/db":      false,
		"redis://host:6379/0":              false,
	} {
		u, err := url.Parse(dsn)
		require.NoErrorf(t, err, "url.Parse принимает %q", dsn)
		assert.Equalf(t, want, AtOutsideUserinfo(u), "«@» вне учётных данных в %q", dsn)
	}
}

// URL PostgreSQL с двумя «@» до первого «/» скрывается целиком: pgx режет
// учётные данные по первому «@», url.Parse — по последнему, и граница пароля
// неизвестна. У mysql:// и redis:// разборщики согласны с url.Parse,
// и там скрывается только пароль.
func TestRedactDSNHidesPostgresURLWithAmbiguousUserinfo(t *testing.T) {
	for _, dsn := range []string{
		"postgres://user:a@b@127.0.0.1:5432/db",
		"postgresql://user:a@b@127.0.0.1/db?sslmode=disable",
		"postgres://user:a%40b@c@127.0.0.1/db",
	} {
		assert.Equalf(t, Redacted, RedactDSN(dsn), "строка %q скрывается целиком", dsn)
	}
	assert.Equalf(t, "mysql://user:"+Redacted+"@127.0.0.1:3306/db", RedactDSN("mysql://user:a@b@127.0.0.1:3306/db"),
		"у mysql:// граница пароля — последний «@», и адрес остаётся читаемым")
	assert.Equalf(t, "postgres://user:"+Redacted+"@127.0.0.1/db", RedactDSN("postgres://user:a%40b@127.0.0.1/db"),
		"закодированный «@» в пароле — обычный пароль: «@» в отрезке один")
}

// Имя параметра-пароля в query сравнивается декодированным: pgx декодирует
// ключ, и «pass%77ord=» для него — password.
func TestRedactDSNHidesPercentEncodedPasswordKey(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgres://u@h/db?pass%77ord=s3cret":        "postgres://u@h/db?pass%77ord=" + Redacted,
		"postgres://u@h/db?%70assword=s3cret&x=1":    "postgres://u@h/db?%70assword=" + Redacted + "&x=1",
		"postgres://u@h/db?bad%zzkey=s3cret":         "postgres://u@h/db?bad%zzkey=" + Redacted,
		"postgres://u@h/db?sslmode=disable&passwd=s": "postgres://u@h/db?sslmode=disable&passwd=" + Redacted,
	} {
		assert.Equalf(t, want, RedactDSN(dsn), "строка %q", dsn)
	}
}
