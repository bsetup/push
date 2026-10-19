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

// Текст отказа драйвера при старте — тот, что serve и inspect печатают в
// stderr, а systemd уносит в journald (при Restart=always — каждые две
// секунды), — не несёт пароля ни одной формы DSN, собранной аудитом
// (internal/config/testdata/hostile/dsn.txt). Хранилище строится той же
// таблицей фабрик, что и в Run: проверяется весь путь «драйвер → обёртка
// build». На коде до шага 17 пароль уходит в текст у четырёх форм: ошибка
// разбора URL (*url.Error) цитирует строку целиком — у mysql:// и redis:// с
// битым «%» и у postgres:// с «/» и «?» в пароле (П3-10; блокер Б5, NFR-22).
func TestDriverStartupErrorsCarryNoPassword(t *testing.T) {
	t.Skip("шаг 17: П3-10")
	raw, err := os.ReadFile(filepath.Join("..", "config", "testdata", "hostile", "dsn.txt"))
	require.NoErrorf(t, err, "набор форм DSN аудита обязан читаться")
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
				// Драйвер без подключения при сборке (redis) отказывает уже на
				// первом обращении: его текст доходит до лога готовности.
				err = st.Ping(context.Background())
				_ = st.Close()
			}

			require.Errorf(t, err, "СУБД на порту 1 недоступна — отказ обязан быть")
			assert.NotContainsf(t, err.Error(), secret, "текст отказа драйвера %s обязан обходиться без пароля: %v", driver, err)
		})
	}
}
