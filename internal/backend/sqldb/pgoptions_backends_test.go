//go:build backends

package sqldb

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Параметр, который оператор задал строкой options стартового пакета — в
// адресе или переменной PGOPTIONS, — драйвер своим умолчанием не перекрывает:
// PostgreSQL применяет отдельные параметры стартового пакета после options
// (process_startup_options), и умолчание драйвера иначе молча побеждало бы
// волю оператора. Формы — `-c имя=значение`, `-cимя=значение`, `--имя=значение`,
// дефис в имени равен подчёркиванию, пробел в значении экранируется «\».
func TestStartupOptionsAreNotOverriddenByDriverDefaults(t *testing.T) {
	cases := map[string]struct {
		options, env string
		isolation    string
		lockTimeout  string
	}{
		"без options — умолчания драйвера": {
			isolation: "read committed", lockTimeout: "4s",
		},
		"options в адресе: -c имя=значение": {
			options:   "-c default_transaction_isolation=serializable",
			isolation: "serializable", lockTimeout: "4s",
		},
		"options в адресе: -cимя и --имя с дефисом и экранированным пробелом": {
			options:   `-clock_timeout=1234 --default-transaction-isolation=repeatable\ read`,
			isolation: "repeatable read", lockTimeout: "1234ms",
		},
		"переменная PGOPTIONS": {
			env:       "-c lock_timeout=2345",
			isolation: "read committed", lockTimeout: "2345ms",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dsn := freshPostgres(t)
			if c.options != "" {
				dsn += "&options=" + strings.ReplaceAll(url.QueryEscape(c.options), "+", "%20")
			}
			t.Setenv("PGOPTIONS", c.env)

			db, err := Open(t.Context(), DriverPostgres, dsn, Pool{})
			require.NoErrorf(t, err, "%s: база обязана открываться", name)
			t.Cleanup(func() { _ = db.Close() })

			var isolation, lockTimeout string
			require.NoErrorf(t, db.QueryRowContext(t.Context(), "SHOW default_transaction_isolation").Scan(&isolation),
				"%s: уровень изоляции сессии обязан читаться", name)
			require.NoErrorf(t, db.QueryRowContext(t.Context(), "SHOW lock_timeout").Scan(&lockTimeout),
				"%s: lock_timeout сессии обязан читаться", name)
			assert.Equalf(t, c.isolation, isolation, "%s: уровень изоляции сессии", name)
			assert.Equalf(t, c.lockTimeout, lockTimeout, "%s: lock_timeout сессии", name)
		})
	}
}
