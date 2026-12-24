//go:build backends

package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Правило ACL из site/content/docs/deployment/redis.md — пользователь на пространство имён
// ключей без каналов и без опасных команд — пускает все три порта: шина — поток,
// то есть ключ, и прав на каналы ей не нужно (ADR-0080). Чужой ключ, канал,
// KEYS, FLUSHDB и CONFIG такому пользователю отвечают NOPERM. Пространство имён
// здесь — префикс теста вместо bspush:; resetchannels — как в документе: на
// Redis 6.2 без него пользователь получал бы все каналы (acl-pubsub-default).
func TestACLRuleFromDeploymentServesAllPorts(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	raw := rawClient(t)
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoErrorf(t, err, "имя пользователя обязано порождаться")
	user := "bspush_acl_" + hex.EncodeToString(b)
	rule := []any{"ACL", "SETUSER", user, "on", ">pw", "resetchannels", "~" + prefix + ":*", "+@all", "-@dangerous"}
	require.NoErrorf(t, raw.Do(t.Context(), rule...).Err(), "пользователь по правилу документа обязан заводиться")
	t.Cleanup(func() { _ = raw.Do(context.Background(), "ACL", "DELUSER", user).Err() })
	opt, err := goredis.ParseURL(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", dsnEnv)
	userDSN := "redis://" + user + ":pw@" + opt.Addr + "/" + strconv.Itoa(opt.DB)
	ref := storestress.Ref(t, 1)

	st, err := NewStore(t.Context(), StoreOptions{DSN: userDSN, KeyPrefix: prefix, Logger: newLogBuffer().logger()})
	require.NoErrorf(t, err, "хранилище обязано открываться под пользователем правила")
	t.Cleanup(func() { _ = st.Close() })
	_, err = storestress.Publish(t.Context(), st, "portal-a", "под ACL", 60, ref)
	require.NoErrorf(t, err, "хранилище обязано фиксировать партию под пользователем правила")

	pr, err := NewPresence(PresenceOptions{DSN: userDSN, KeyPrefix: prefix})
	require.NoErrorf(t, err, "присутствие обязано открываться под пользователем правила")
	t.Cleanup(func() { _ = pr.Close() })
	require.NoErrorf(t, pr.Touch(t.Context(), "portal-a", []channel.Ref{ref}), "метка присутствия обязана ставиться")
	online, err := pr.Online(t.Context(), "portal-a", []channel.Ref{ref})
	require.NoErrorf(t, err, "метки присутствия обязаны читаться")
	assert.Equalf(t, []bool{true}, online, "поставленная метка обязана читаться")
	require.NoErrorf(t, pr.PublishStats(t.Context(), push.ProcessStats{UID: "host-a-1-a"}),
		"запись процесса обязана публиковаться")
	procs, err := pr.Processes(t.Context())
	require.NoErrorf(t, err, "реестр процессов обязан читаться")
	assert.Lenf(t, procs, 1, "в реестре — опубликованная запись процесса: %+v", procs)

	recv, err := NewBus(BusOptions{DSN: userDSN, Origin: "host-b-1-b", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина обязана открываться под пользователем правила")
	t.Cleanup(func() { _ = recv.Close() })
	stream, err := recv.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender, err := NewBus(BusOptions{DSN: userDSN, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("под ACL")), "публикация на шину обязана пройти")
	env := awaitEnvelope(t, stream, "конверт под пользователем правила")
	assert.Equalf(t, "под ACL", env.Message.GetBody(),
		"шина под пользователем правила доставляет: первой в потоке — не отметка разрыва, а конверт, %+v", env)

	c := goredis.NewClient(&goredis.Options{Addr: opt.Addr, DB: opt.DB, Username: user, Password: "pw"})
	t.Cleanup(func() { _ = c.Close() })
	for name, call := range map[string]func() error{
		"чужой ключ": func() error { return c.Get(t.Context(), "чужое:"+prefix).Err() },
		"канал":      func() error { return c.Publish(t.Context(), prefix+":bus", "x").Err() },
		"KEYS":       func() error { return c.Keys(t.Context(), prefix+":*").Err() },
		"CONFIG":     func() error { return c.ConfigGet(t.Context(), "maxmemory-policy").Err() },
	} {
		refusal := call()
		if assert.Errorf(t, refusal, "%s: пользователю правила обязан отвечать отказ", name) {
			assert.Containsf(t, refusal.Error(), "NOPERM", "%s: отказ — списком доступа: %v", name, refusal)
		}
	}
	// HELLO — им проверка политики узнаёт соединения Sentinel (policy.go,
	// ADR-0081) — правило пускает: команда в категориях @fast и @connection.
	hello, err := c.Do(t.Context(), "HELLO").Result()
	require.NoErrorf(t, err, "HELLO без аргументов пользователю правила обязан отвечать")
	assert.Containsf(t, fmt.Sprint(hello), "standalone", "HELLO называет режим сервера: %v", hello)
	// FLUSHDB — пробой (ACL DRYRUN): ошибка в правиле иначе стёрла бы ключи
	// тестов соседних пакетов на том же сервере.
	verdict, err := raw.Do(t.Context(), "ACL", "DRYRUN", user, "FLUSHDB").Text()
	require.NoErrorf(t, err, "пробный запуск команды под пользователем обязан отвечать")
	assert.NotEqualf(t, "OK", verdict, "FLUSHDB пользователю правила обязан быть запрещён: %s", verdict)
}
