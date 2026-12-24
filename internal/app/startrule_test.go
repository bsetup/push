package app

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

func TestUnreachableServicesDoNotStopStartup(t *testing.T) {
	for name, drivers := range map[string][3]config.Driver{
		"postgres": {
			{Name: config.DriverPostgres, DSN: "postgres://u:p@127.0.0.1:1/db?sslmode=disable"},
			{Name: config.DriverLocal},
			{Name: config.DriverSQL, DSN: "postgres://u:p@127.0.0.1:1/db?sslmode=disable"},
		},
		"mysql": {
			{Name: config.DriverMySQL, DSN: "u:p@tcp(127.0.0.1:1)/db"},
			{Name: config.DriverLocal},
			{Name: config.DriverSQL, DSN: "u:p@tcp(127.0.0.1:1)/db"},
		},
		"redis": {
			{Name: config.DriverRedis, DSN: "redis://127.0.0.1:1/0"},
			{Name: config.DriverRedis, DSN: "redis://127.0.0.1:1/0"},
			{Name: config.DriverRedis, DSN: "redis://127.0.0.1:1/0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := runConfig(t, "127.0.0.1:0")
			// go-redis повторяет подключение и команды, поэтому срок операции укорочен.
			for i := range drivers {
				drivers[i].OpTimeout = config.Duration(300 * time.Millisecond)
			}
			cfg.Store, cfg.Bus.Driver, cfg.Presence = drivers[0], drivers[1], drivers[2]

			out := &syncBuffer{}
			done, cancel := startRun(cfg, nil, out)
			defer cancel()
			waitStarted(t, out)

			address := observabilityAddress(t, out)
			assert.Equalf(t, http.StatusOK, probe(t, http.MethodGet, "http://"+address+"/healthz"),
				"процесс жив и при недоступном хранилище")
			assert.Equalf(t, http.StatusServiceUnavailable, probe(t, http.MethodGet, "http://"+address+"/readyz"),
				"недоступное хранилище делает узел неготовым")
			assert.Containsf(t, out.String(), "недоступно при старте",
				"недоступность при старте обязана оставлять запись в логе, лог: %q", out.String())

			cancel()
			require.NoErrorf(t, waitDone(t, done), "остановка процесса с недоступным хранилищем обязана завершаться без ошибки")
		})
	}
}
