//go:build backends

package redis

import (
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/bustest"
	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
)

// Драйвер на Redis Sentinel (ADR-0081). Стенд — make test/redis-ha
// (test/redis-ha/run.sh): мастер, реплика и три Sentinel с разными паролями
// у Redis с данными и у Sentinel; адрес — в TEST_REDIS_SENTINEL_DSN. Тесты
// переключения меняют мастера стенда и идут только там, а не на общем Redis
// job backends.

// sentinelEnv — переменная с адресом стенда Sentinel (docs/development/testing.md §5).
const sentinelEnv = "TEST_REDIS_SENTINEL_DSN"

// sentinelStand — стенд глазами теста: адрес драйвера и клиент данных через
// Sentinel в обход драйвера.
type sentinelStand struct {
	dsn  string
	opt  *goredis.FailoverOptions
	data *goredis.Client
}

// newSentinelStand отдаёт стенд или пропускает тест без адреса.
func newSentinelStand(t *testing.T) *sentinelStand {
	t.Helper()
	dsn := os.Getenv(sentinelEnv)
	if dsn == "" {
		t.Skipf("%s не задан: тест требует стенда Redis Sentinel (make test/redis-ha)", sentinelEnv)
	}
	addr, err := config.ParseRedisAddress(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", sentinelEnv)
	opt := addr.Failover
	require.NotNilf(t, opt, "адрес %s — адрес Sentinel", sentinelEnv)
	data := goredis.NewFailoverClient(opt)
	t.Cleanup(func() { _ = data.Close() })
	return &sentinelStand{dsn: dsn, opt: opt, data: data}
}

// Драйвер проходит контрактный набор порта Store (NFR-10) через Sentinel: тот
// же скрипт партии, та же раскладка ключей, другой клиент.
func TestSentinelStoreSatisfiesPortContract(t *testing.T) {
	stand := newSentinelStand(t)
	var seq atomic.Int64

	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		prefix := testPrefix(t) + ":" + strconv.FormatInt(seq.Add(1), 10)
		st, err := NewStore(t.Context(), StoreOptions{
			DSN: stand.dsn, KeyPrefix: prefix, Now: o.Now, MessageTTL: o.MessageTTL, ChannelTTL: o.ChannelTTL,
		})
		require.NoErrorf(t, err, "хранилище обязано собираться на адресе %s", sentinelEnv)
		t.Cleanup(func() { dropKeysOn(t, stand.data, prefix) })
		t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
		return st
	})
}

// Драйвер проходит контрактный набор порта Bus через Sentinel: публикация и
// чтение потока — клиенты failover, у чтения свой на одно соединение.
func TestSentinelBusSatisfiesPortContract(t *testing.T) {
	stand := newSentinelStand(t)

	bustest.Run(t, func(t *testing.T, o bustest.Options) push.Bus {
		t.Cleanup(func() { dropKeysOn(t, stand.data, testPrefix(t)) })
		b, err := NewBus(BusOptions{DSN: stand.dsn, Origin: o.Origin, KeyPrefix: testPrefix(t)})
		require.NoErrorf(t, err, "шина инстанса %q обязана открываться", o.Origin)
		t.Cleanup(func() { _ = b.Close() })
		return b
	})
}

// Драйвер проходит контрактный набор порта Presence через Sentinel.
func TestSentinelPresenceSatisfiesPortContract(t *testing.T) {
	stand := newSentinelStand(t)

	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		prefix := testPrefix(t)
		p, err := NewPresence(PresenceOptions{
			DSN: stand.dsn, KeyPrefix: prefix, OnlineTTL: o.OnlineTTL, OnlineDelta: o.OnlineDelta, Now: o.Now,
		})
		require.NoErrorf(t, err, "реестр присутствия обязан открываться")
		t.Cleanup(func() {
			dropKeysOn(t, stand.data, prefix)
			_ = p.Close()
		})
		return p
	})
}

// sentinel — клиент первого Sentinel адреса, с учётными данными Sentinel.
func (s *sentinelStand) sentinel(t *testing.T) *goredis.SentinelClient {
	t.Helper()
	c := goredis.NewSentinelClient(&goredis.Options{
		Addr: s.opt.SentinelAddrs[0], Username: s.opt.SentinelUsername, Password: s.opt.SentinelPassword,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// node — клиент узла с данными по его адресу, с учётными данными Redis.
func (s *sentinelStand) node(t *testing.T, addr string) *goredis.Client {
	t.Helper()
	c := goredis.NewClient(&goredis.Options{Addr: addr, Username: s.opt.Username, Password: s.opt.Password})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// master — адрес мастера, как его называет Sentinel.
func (s *sentinelStand) master(t *testing.T) string {
	t.Helper()
	addr, err := s.sentinel(t).GetMasterAddrByName(t.Context(), s.opt.MasterName).Result()
	require.NoErrorf(t, err, "Sentinel обязан называть мастера %q", s.opt.MasterName)
	return addr[0] + ":" + addr[1]
}

// synced ждёт, пока реплика подтвердит всё записанное на мастере: запись и
// WAIT идут одним соединением, а репликация — одним упорядоченным потоком,
// и подтверждение поздней записи подтверждает все ранние. Реплика, только
// что пониженная из мастеров, сначала догоняет нового мастера целиком, и
// WAIT повторяется, пока она не подтвердит.
func (s *sentinelStand) synced(t *testing.T, master *goredis.Client) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		conn := master.Conn()
		defer func() { _ = conn.Close() }()
		if conn.Set(t.Context(), "bspush-test:sync", time.Now().UnixNano(), time.Minute).Err() != nil {
			return false
		}
		acked, err := conn.Do(t.Context(), "WAIT", 1, 1000).Int()
		return err == nil && acked == 1
	}, 60*time.Second, 100*time.Millisecond, "реплика обязана подтвердить записанное до переключения")
}

// failover переключает мастера командой SENTINEL FAILOVER и ждёт, пока
// Sentinel назовёт новый, а прежний станет репликой: запись на прежний мастер
// в окне до его понижения потерялась бы при асинхронной репликации — это
// остаточный случай ADR-0081, а не предмет тестов. Отвечает адресами
// прежнего и нового мастера.
func (s *sentinelStand) failover(t *testing.T) (from, to string) {
	t.Helper()
	watch := s.sentinel(t)
	from = s.master(t)
	// Sentinel отвечает NOGOODSLAVE, пока не увидел реплику годной (сведения
	// о ней он обновляет раз в 10 с), и INPROG, пока идёт прошлое
	// переключение.
	require.Eventuallyf(t, func() bool {
		return watch.Failover(t.Context(), s.opt.MasterName).Err() == nil
	}, 60*time.Second, 200*time.Millisecond, "Sentinel обязан принять SENTINEL FAILOVER")
	require.Eventuallyf(t, func() bool {
		to = s.master(t)
		return to != from
	}, 60*time.Second, 100*time.Millisecond, "Sentinel обязан назвать нового мастера")
	old := s.node(t, from)
	require.Eventuallyf(t, func() bool {
		role, err := old.Do(t.Context(), "ROLE").Slice()
		return err == nil && len(role) > 0 && role[0] == "slave"
	}, 60*time.Second, 100*time.Millisecond, "прежний мастер %s обязан стать репликой", from)
	return from, to
}
