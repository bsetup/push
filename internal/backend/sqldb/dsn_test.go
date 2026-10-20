package sqldb

import (
	"testing"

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
