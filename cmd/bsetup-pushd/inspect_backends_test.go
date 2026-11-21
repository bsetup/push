//go:build backends

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/redis"
	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// liveDrivers — пара драйверов хранилища и присутствия; env называет
// переменную со строкой подключения живого сервера.
type liveDrivers struct {
	name           string
	env            string
	storeDriver    string
	presenceDriver string
}

// На sqlite, redis, MySQL и PostgreSQL один и тот же вопрос об одном и том же
// состоянии даёт один и тот же ответ inspect (FR-50). Эталон — файловая пара
// драйверов sqlite, с ним сравниваются остальные.
//
// Данные разведены по случайному каналу на каждый прогон: сервер СУБД у
// прогона один, пакеты тестов Go идут параллельно, а префикса ключей в
// конфигурации нет.
func TestInspectAnswersIdenticallyOnLiveDrivers(t *testing.T) {
	priv := randomChannelID(t)
	body := `{"module_id":"pull","command":"одно и то же"}`

	file := filepath.Join(t.TempDir(), "push.db")
	want := inspectLive(t, liveDrivers{name: "sqlite", storeDriver: "sqlite", presenceDriver: "sql"},
		file, filepath.Join(t.TempDir(), "presence.db"), priv, body)
	require.Containsf(t, want, "история: 1", "эталонный ответ обязан быть непустым: %q", want)
	require.Containsf(t, want, "присутствие: онлайн",
		"эталонный ответ обязан видеть поставленную метку присутствия: %q", want)

	for _, d := range []liveDrivers{
		{name: "redis", env: "TEST_REDIS_DSN", storeDriver: "redis", presenceDriver: "redis"},
		{name: "mysql", env: "TEST_MYSQL_DSN", storeDriver: "mysql", presenceDriver: "sql"},
		{name: "postgres", env: "TEST_POSTGRES_DSN", storeDriver: "postgres", presenceDriver: "sql"},
	} {
		t.Run(d.name, func(t *testing.T) {
			dsn := os.Getenv(d.env)
			if dsn == "" {
				t.Skipf("%s не задан: тест требует живого %s", d.env, d.name)
			}

			got := inspectLive(t, d, dsn, dsn, priv, body)

			assert.Equalf(t, normalize(want), normalize(got),
				"ответ на %s обязан совпадать с эталонным:\n%s\n---\n%s", d.name, want, got)
		})
	}
}

// inspectLive наполняет хранилище и присутствие названных драйверов и
// возвращает вывод inspect по этому состоянию.
func inspectLive(t *testing.T, d liveDrivers, storeDSN, presenceDSN, priv, body string) string {
	t.Helper()
	id, err := channel.ParseID(priv)
	require.NoErrorf(t, err, "разбор канала")
	rcpt := []channel.Ref{{Private: id}}

	seedLiveStore(t, d.storeDriver, storeDSN, rcpt, body)
	seedLivePresence(t, d.presenceDriver, presenceDSN, rcpt)

	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "single"
[[tenant]]
id = "default"
key = %q
[store]
driver = %q
dsn = %q
[bus]
driver = "local"
[presence]
driver = %q
dsn = %q
[observability]
address = "127.0.0.1:0"
`, cliKey, d.storeDriver, storeDSN, d.presenceDriver, presenceDSN))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-tenant", "default", "-channel", priv,
		"-history", "-presence", "-tenants"}, &out, &errOut)

	require.Zerof(t, code, "inspect на драйвере %s обязан завершаться нулём, stderr: %q", d.name, errOut.String())
	return out.String()
}

// storeWriter — хранилище глазами наполнения: тест кладёт запись тем же
// драйвером, каким её потом прочитает inspect.
type storeWriter interface {
	Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error)
	Close() error
}

func seedLiveStore(t *testing.T, driver, dsn string, rcpt []channel.Ref, body string) {
	t.Helper()
	var (
		st  storeWriter
		err error
	)
	switch driver {
	case "sqlite":
		st, err = sqlite.NewStore(t.Context(), dsn, sqlite.Options{
			MessageTTL: 24 * time.Hour, ChannelTTL: 24 * time.Hour,
		})
	case "redis":
		st, err = redis.NewStore(t.Context(), redis.StoreOptions{
			DSN: dsn, MessageTTL: 24 * time.Hour, ChannelTTL: 24 * time.Hour,
		})
	default:
		st, err = sqldb.NewStore(t.Context(), sqldb.StoreOptions{
			Driver: driver, DSN: dsn, MessageTTL: 24 * time.Hour, ChannelTTL: 24 * time.Hour,
		})
	}
	require.NoErrorf(t, err, "открыть хранилище %s", driver)
	defer func() { require.NoErrorf(t, st.Close(), "закрыть хранилище %s", driver) }()

	_, err = st.Commit(t.Context(), "default", []push.Draft{{
		Message: &pb.OutgoingMessage{Body: body, Expiry: 3600, Sender: &pb.Sender{Type: pb.SenderType_BACKEND}},
		Rcpt:    rcpt,
	}})
	require.NoErrorf(t, err, "запись сообщения на %s", driver)
}

// presenceWriter — присутствие глазами наполнения.
type presenceWriter interface {
	Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error
	Close() error
}

func seedLivePresence(t *testing.T, driver, dsn string, rcpt []channel.Ref) {
	t.Helper()
	var (
		pr  presenceWriter
		err error
	)
	if driver == "redis" {
		pr, err = redis.NewPresence(redis.PresenceOptions{
			DSN: dsn, OnlineTTL: 120 * time.Second, OnlineDelta: 10 * time.Second,
		})
	} else {
		pr, err = sqldb.NewPresence(t.Context(), sqldb.PresenceOptions{
			DSN: dsn, OnlineTTL: 120 * time.Second, OnlineDelta: 10 * time.Second,
		})
	}
	require.NoErrorf(t, err, "открыть реестр присутствия %s", driver)
	defer func() {
		require.NoErrorf(t, pr.Close(), "закрыть реестр присутствия %s", driver)
	}()

	require.NoErrorf(t, pr.Touch(t.Context(), "default", rcpt), "поставить метку присутствия на %s", driver)
}

// randomChannelID выдаёт канал прогона: 32 hex-символа в нижнем регистре, как
// того требует грамматика (FR-02).
func randomChannelID(t *testing.T) string {
	t.Helper()
	var raw [16]byte
	_, err := rand.Read(raw[:])
	require.NoErrorf(t, err, "случайный идентификатор канала")
	return hex.EncodeToString(raw[:])
}

// FR-50: inspect -processes на живом Redis печатает раздел процессов.
// Сравнивать его пословно с эталоном нельзя: реестр процессов общий, и в нём
// видны процессы соседних тестов. Поэтому тест проверяет наличие раздела.
func TestInspectListsProcessesOnLivePresence(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_DSN не задан: тест требует живого Redis")
	}

	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "cluster"
[[tenant]]
id = "default"
key = %q
[store]
driver = "redis"
dsn = %q
[bus]
driver = "redis"
dsn = %q
[presence]
driver = "redis"
dsn = %q
[observability]
address = "127.0.0.1:0"
`, cliKey, dsn, dsn, dsn))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-processes"}, &out, &errOut)

	require.Zerof(t, code, "inspect -processes обязан завершаться нулём, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "процессы: ", "раздел живых процессов обязан присутствовать: %q", out.String())
}

// inspect открывает присутствие Redis только на чтение (ADR-0041): записи
// процессов, мёртвые по его часам, он не вычищает — ни из индекса, ни сами
// ключи. Иначе inspect с убежавшими часами стирал бы записи живых инстансов.
func TestInspectKeepsProcessRecordsOnLiveRedis(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_DSN не задан: тест требует живого Redis")
	}
	uid := "inspect-" + randomChannelID(t)
	past := func() time.Time { return time.Now().Add(-time.Hour) }
	server, err := redis.NewPresence(redis.PresenceOptions{DSN: dsn, Now: past})
	require.NoErrorf(t, err, "реестр присутствия сервера")
	t.Cleanup(func() { _ = server.Close() })
	raw := goredis.NewClient(mustRedisOptions(t, dsn))
	t.Cleanup(func() {
		ctx := context.Background()
		_ = raw.SRem(ctx, "bspush:{proc}", uid).Err()
		_ = raw.Del(ctx, "bspush:{proc}:uid:"+uid).Err()
		_ = raw.Close()
	})
	require.NoErrorf(t, server.PublishStats(t.Context(), push.ProcessStats{UID: uid, PID: 1}), "запись процесса час назад")
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "cluster"
[[tenant]]
id = "default"
key = %q
[store]
driver = "redis"
dsn = %q
[bus]
driver = "redis"
dsn = %q
[presence]
driver = "redis"
dsn = %q
[observability]
address = "127.0.0.1:0"
`, cliKey, dsn, dsn, dsn))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-processes"}, &out, &errOut)

	require.Zerof(t, code, "inspect -processes обязан завершаться нулём, stderr: %q", errOut.String())
	assert.NotContainsf(t, out.String(), uid, "мёртвая запись в выдачу не попадает: %q", out.String())
	member, err := raw.SIsMember(t.Context(), "bspush:{proc}", uid).Result()
	require.NoError(t, err)
	assert.Truef(t, member, "uid остаётся в индексе процессов: inspect ничего не вычищает")
	exists, err := raw.Exists(t.Context(), "bspush:{proc}:uid:"+uid).Result()
	require.NoError(t, err)
	assert.Equalf(t, int64(1), exists, "запись процесса остаётся: inspect ничего не удаляет")
}

func mustRedisOptions(t *testing.T, dsn string) *goredis.Options {
	t.Helper()
	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес TEST_REDIS_DSN")
	return opt
}
