//go:build backends

package app

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func TestRunPublishesToRedisBusWithProcessUID(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_DSN не задан: тест требует живого Redis")
	}

	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес TEST_REDIS_DSN обязан разбираться")
	opt.ContextTimeoutEnabled = true
	client := goredis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	const busKey = "bspush:{bus}"
	last, err := client.XRevRangeN(t.Context(), busKey, "+", "-", 1).Result()
	require.NoErrorf(t, err, "поток шины обязан читаться")
	pos := "0-0"
	if len(last) > 0 {
		pos = last[0].ID
	}

	out := &syncBuffer{}
	done, cancel := startRun(redisRunConfig(t, dsn), nil, out)
	defer cancel()
	waitStarted(t, out)

	started := logRecord(t, out.String(), "процесс запущен")
	uid, _ := started["uid"].(string)
	require.NotEmptyf(t, uid, "запись о запуске обязана нести uid процесса, запись: %v", started)
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	body := "тело публикации " + rand.Text()
	resp, err := testClient(t).Post(
		"http://"+address+"/bitrix/pub/?CHANNEL_ID=aa000000000000000000000000000001",
		"text/plain", strings.NewReader(body))
	require.NoErrorf(t, err, "маршрут публикации обязан принимать запрос")
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация обязана отвечать 200")

	readCtx, cancelRead := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRead()

	payload := ""
	for payload == "" {
		got, err := client.XRead(readCtx, &goredis.XReadArgs{
			Streams: []string{busKey, pos},
			Block:   5 * time.Second,
		}).Result()
		require.NoErrorf(t, err, "конверт обязан встать в поток шины")
		for _, m := range got[0].Messages {
			pos = m.ID
			if raw, ok := m.Values["envelope"].(string); ok && strings.Contains(raw, body) {
				payload = raw
			}
		}
	}
	// Кодек драйвера закрыт; обе проверяемые строки записаны в конверт как есть.
	assert.Containsf(t, payload, uid, "конверт обязан нести uid процесса-издателя (FR-38), uid = %q", uid)

	cancel()
	require.NoError(t, waitDone(t, done))
}

func TestRedisBusFactoryCarriesProcessUIDToDriver(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_DSN не задан: тест требует живого Redis")
	}

	const own = "host-own-84213-9f2c7a1b"
	deps := driverDeps{Origin: own, Logger: slog.New(slog.DiscardHandler)}
	b, err := busFactories[config.DriverRedis](t.Context(), config.Driver{Name: config.DriverRedis, DSN: dsn}, deps)
	require.NoErrorf(t, err, "фабрика обязана собрать шину")
	t.Cleanup(func() { _ = b.Close() })

	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	require.NoErrorf(t, b.Publish(t.Context(), busEnvelope(own, "своё")), "публикация обязана проходить")
	require.NoErrorf(t, b.Publish(t.Context(), busEnvelope("host-other-1-b", "чужое")), "публикация обязана проходить")

	select {
	case env := <-stream:
		assert.Equalf(t, "чужое", env.Message.GetBody(),
			"первым обязан прийти чужой конверт: собственный отбрасывает приёмник драйвера (FR-38)")
	case <-time.After(5 * time.Second):
		t.Fatalf("чужой конверт не дошёл: uid процесса не доехал до драйвера или доставка не работает")
	}
}

func busEnvelope(origin, body string) push.Envelope {
	return push.Envelope{
		Origin:  origin,
		Tenant:  "portal-a",
		Message: &pb.OutgoingMessage{Id: make([]byte, 13), Body: body, Expiry: 60},
	}
}

func redisRunConfig(t *testing.T, dsn string) config.Config {
	t.Helper()
	src := `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[bus]
driver = "redis"
dsn = "` + dsn + `"
[presence]
driver = "redis"
dsn = "` + dsn + `"
[[listener]]
address = "127.0.0.1:0"
routes = ["pub"]
[log]
level = "info"
format = "json"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовый конфиг обязан быть валидным")
	cfg.Server.ShutdownDelay = config.Duration(10 * time.Millisecond)
	return cfg
}
