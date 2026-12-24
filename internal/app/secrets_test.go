package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

func TestDriverStartupErrorsCarryNoPassword(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "config", "testdata", "hostile", "dsn.txt"))
	require.NoErrorf(t, err, "набор враждебных форм DSN обязан читаться")
	deps := driverDeps{Limits: runConfig(t, "127.0.0.1:0").Limits, Metrics: stats.NewMetrics(), Logger: discardLogger()}

	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		require.Lenf(t, f, 3, "строка набора — драйвер, DSN и секрет через табуляцию: %q", line)
		driver, dsn, secret := f[0], f[1], f[2]

		t.Run(driver+" "+secret, func(t *testing.T) {
			st, err := build(context.Background(), "store", storeFactories, config.Driver{Name: driver, DSN: dsn}, deps)
			if err == nil {
				// Redis подключается только при первом обращении.
				err = st.Ping(context.Background())
				_ = st.Close()
			}

			require.Errorf(t, err, "СУБД на порту 1 недоступна — отказ обязан быть")
			assert.NotContainsf(t, err.Error(), secret, "текст отказа драйвера %s обязан обходиться без пароля: %v", driver, err)
		})
	}
}

func TestDriverStartupErrorsQuoteNoFragmentOfPassword(t *testing.T) {
	deps := driverDeps{Limits: runConfig(t, "127.0.0.1:0").Limits, Metrics: stats.NewMetrics(), Logger: discardLogger()}
	forms := []struct{ driver, dsn, fragment string }{
		{"mysql", "mysql://user:PWFRAGMENTMY/tail@127.0.0.1:1/db", "PWFRAGMENTMY"},
		{"postgres", "postgres://user:PWFRAGMENTPG/tail@127.0.0.1:1/db", "PWFRAGMENTPG"},
		{"redis", "redis://:PWFRAGMENTRD/tail@127.0.0.1:1/0", "PWFRAGMENTRD"},
	}

	for _, f := range forms {
		t.Run(f.driver, func(t *testing.T) {
			st, err := build(context.Background(), "store", storeFactories, config.Driver{Name: f.driver, DSN: f.dsn}, deps)
			if err == nil {
				err = st.Ping(context.Background())
				_ = st.Close()
			}

			require.Errorf(t, err, "строка с «/» в пароле не разбирается — отказ обязан быть")
			assert.NotContainsf(t, err.Error(), f.fragment,
				"текст отказа драйвера %s не должен цитировать начало пароля: %v", f.driver, err)
		})
	}
}

func TestDriverRefusesDSNWithAtOutsideUserinfo(t *testing.T) {
	deps := driverDeps{Limits: runConfig(t, "127.0.0.1:0").Limits, Metrics: stats.NewMetrics(), Logger: discardLogger()}
	forms := []struct{ driver, dsn, secret string }{
		{"mysql", "mysql://user:/MYATSECRET@127.0.0.1:1/db", "MYATSECRET"},
		{"mysql", "mysql://user:12#MYATSECRET@127.0.0.1:1/db", "MYATSECRET"},
		{"postgres", "postgres://user:/PGATSECRET@127.0.0.1:1/db", "PGATSECRET"},
		{"postgres", "postgres://user:12?PGATSECRET@127.0.0.1:1/db", "PGATSECRET"},
		{"redis", "redis://:/RDATSECRET@127.0.0.1:1/0", "RDATSECRET"},
		{"redis", "redis://:12#RDATSECRET@127.0.0.1:1/0", "RDATSECRET"},
	}

	for _, f := range forms {
		t.Run(f.dsn, func(t *testing.T) {
			st, err := build(context.Background(), "store", storeFactories, config.Driver{Name: f.driver, DSN: f.dsn}, deps)
			if err == nil {
				_ = st.Close()
			}

			require.Errorf(t, err, "строка с «@» вне учётных данных обязана отвергаться при сборке драйвера %s", f.driver)
			assert.Containsf(t, err.Error(), "не разобран", "отказ обязан называть причину: %v", err)
			assert.NotContainsf(t, err.Error(), f.secret, "отказ не цитирует пароль: %v", err)
		})
	}
}
