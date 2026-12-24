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

const sentinelEnv = "TEST_REDIS_SENTINEL_DSN"

type sentinelStand struct {
	dsn  string
	opt  *goredis.FailoverOptions
	data *goredis.Client
}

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

func (s *sentinelStand) sentinel(t *testing.T) *goredis.SentinelClient {
	t.Helper()
	c := goredis.NewSentinelClient(&goredis.Options{
		Addr: s.opt.SentinelAddrs[0], Username: s.opt.SentinelUsername, Password: s.opt.SentinelPassword,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (s *sentinelStand) node(t *testing.T, addr string) *goredis.Client {
	t.Helper()
	c := goredis.NewClient(&goredis.Options{Addr: addr, Username: s.opt.Username, Password: s.opt.Password})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (s *sentinelStand) master(t *testing.T) string {
	t.Helper()
	addr, err := s.sentinel(t).GetMasterAddrByName(t.Context(), s.opt.MasterName).Result()
	require.NoErrorf(t, err, "Sentinel обязан называть мастера %q", s.opt.MasterName)
	return addr[0] + ":" + addr[1]
}

// WAIT подтверждает записи своего соединения в порядке репликации.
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

// До понижения старого мастера запись могла бы потеряться (ADR-0081).
func (s *sentinelStand) failover(t *testing.T) (from, to string) {
	t.Helper()
	watch := s.sentinel(t)
	from = s.master(t)
	// Sentinel временно отвечает NOGOODSLAVE или INPROG.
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
