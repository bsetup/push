package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NFR-22: строку подключения печатают подкоманды config и inspect, а в ней
// живёт пароль СУБД. Форм у строки две — URL (redis, postgres) и своя у mysql,
// — и обе обязаны выходить наружу без пароля.
func TestRedactDSNHidesPassword(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want string
	}{
		{"redis с пользователем", "redis://bs:s3cr3t@10.0.0.1:6379/0", "redis://bs:[скрыто]@10.0.0.1:6379/0"},
		{"redis без пользователя", "redis://:s3cr3t@10.0.0.1:6379/0", "redis://:[скрыто]@10.0.0.1:6379/0"},
		{"redis без пароля", "redis://10.0.0.1:6379/0", "redis://10.0.0.1:6379/0"},
		{"postgres с параметрами", "postgres://bs:s3cr3t@db:5432/push?sslmode=disable", "postgres://bs:[скрыто]@db:5432/push?sslmode=disable"},
		{"postgres с паролем в query", "postgres://db:5432/push?password=s3cr3t&sslmode=disable", "postgres://db:5432/push?password=[скрыто]&sslmode=disable"},
		{"mysql", "bs:s3cr3t@tcp(db:3306)/push?parseTime=true", "bs:[скрыто]@tcp(db:3306)/push?parseTime=true"},
		{"mysql с собакой в пароле", "bs:p@ss@tcp(db:3306)/push", "bs:[скрыто]@tcp(db:3306)/push"},
		{"mysql без пароля", "bs@tcp(db:3306)/push", "bs@tcp(db:3306)/push"},
		{"путь к файлу sqlite", "/var/lib/bsetup-pushd/push.db", "/var/lib/bsetup-pushd/push.db"},
		{"sqlite с параметрами", "file:./data/push.db?_pragma=busy_timeout(5000)", "file:./data/push.db?_pragma=busy_timeout(5000)"},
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

// Адрес хранилища правят переменной окружения, и печатать её эффект — весь
// смысл полной формы config (FR-49): напечатанное обязано быть тем, к чему
// процесс подключится, а не тем, что записано в файле.
func TestRedactDSNKeepsAddressReadable(t *testing.T) {
	got := RedactDSN("redis://bs:s3cr3t@redis-01.internal:6379/3")

	require.Containsf(t, got, "redis-01.internal:6379/3", "адрес обязан остаться читаемым: %q", got)
}
