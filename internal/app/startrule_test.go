package app

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Недоступный при старте сервис порта старт не останавливает — ни у
// хранилища, ни у присутствия, ни у шины (ADR-0035, П8-13): процесс поднимает
// слушатели, /healthz отвечает 200, а /readyz — 503, пока недоступно
// хранилище. На коде до шага 18 так вели себя только драйверы redis, а MySQL
// и PostgreSQL отказывали при старте: одно и то же событие давало два разных
// исхода в зависимости от СУБД.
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
			// Срок операции короче умолчания: старт ждёт первую попытку связи
			// с хранилищем и первую публикацию записи процесса не дольше
			// op_timeout, а go-redis до отказа повторяет и подключение, и
			// команду.
			for i := range drivers {
				drivers[i].OpTimeout = config.Duration(300 * time.Millisecond)
			}
			cfg.Store, cfg.Bus, cfg.Presence = drivers[0], drivers[1], drivers[2]

			out := &syncBuffer{}
			done, cancel := startRun(cfg, nil, out)
			defer cancel()
			waitStarted(t, out)

			address := observabilityAddress(t, out)
			assert.Equalf(t, http.StatusOK, probe(t, http.MethodGet, "http://"+address+"/healthz"),
				"процесс жив и при недоступном хранилище")
			assert.Equalf(t, http.StatusServiceUnavailable, probe(t, http.MethodGet, "http://"+address+"/readyz"),
				"недоступное хранилище делает узел неготовым")
			assert.Truef(t, strings.Contains(out.String(), "недоступно при старте"),
				"недоступность при старте обязана оставлять запись в логе, лог: %q", out.String())

			cancel()
			require.NoErrorf(t, waitDone(t, done), "остановка процесса с недоступным хранилищем обязана завершаться без ошибки")
		})
	}
}
