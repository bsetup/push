//go:build backends

package redis

import (
	"context"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/bustest"
	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
)

// CROSSSLOT проверяет слот и на одноузловом кластере.

const clusterEnv = "TEST_REDIS_CLUSTER_DSN"

type clusterStand struct {
	dsn  string
	opt  *goredis.ClusterOptions
	data *goredis.ClusterClient
}

func newClusterStand(t *testing.T) *clusterStand {
	t.Helper()
	dsn := os.Getenv(clusterEnv)
	if dsn == "" {
		t.Skipf("%s не задан: тест требует Redis Cluster (make test/redis-cluster, make test/redis-ha)", clusterEnv)
	}
	addr, err := config.ParseRedisAddress(dsn)
	require.NoErrorf(t, err, "адрес %s обязан разбираться", clusterEnv)
	opt := addr.Cluster
	require.NotNilf(t, opt, "адрес %s — адрес Redis Cluster", clusterEnv)
	data := goredis.NewClusterClient(opt)
	t.Cleanup(func() { _ = data.Close() })
	return &clusterStand{dsn: dsn, opt: opt, data: data}
}

// KEYS видит только узел, а DEL разных слотов запрещён (CROSSSLOT).
// При t.Cleanup контекст теста уже отменён.
func (s *clusterStand) dropKeys(t *testing.T, prefix string) {
	t.Helper()
	err := s.data.ForEachMaster(context.Background(), func(ctx context.Context, node *goredis.Client) error {
		keys, err := node.Keys(ctx, prefix+"*").Result()
		if err != nil || len(keys) == 0 {
			return err
		}
		_, err = node.Pipelined(ctx, func(p goredis.Pipeliner) error {
			for _, key := range keys {
				p.Del(ctx, key)
			}
			return nil
		})
		return err
	})
	require.NoErrorf(t, err, "удаление ключей теста на мастерах кластера обязано пройти")
}

func TestRedisClusterStoreSatisfiesPortContract(t *testing.T) {
	stand := newClusterStand(t)
	var seq atomic.Int64

	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		prefix := testPrefix(t) + ":" + strconv.FormatInt(seq.Add(1), 10)
		st, err := NewStore(t.Context(), StoreOptions{
			DSN: stand.dsn, KeyPrefix: prefix, Now: o.Now, MessageTTL: o.MessageTTL, ChannelTTL: o.ChannelTTL,
		})
		require.NoErrorf(t, err, "хранилище обязано собираться на адресе %s", clusterEnv)
		t.Cleanup(func() { stand.dropKeys(t, prefix) })
		t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
		return st
	})
}

func TestRedisClusterBusSatisfiesPortContract(t *testing.T) {
	stand := newClusterStand(t)

	bustest.Run(t, func(t *testing.T, o bustest.Options) push.Bus {
		t.Cleanup(func() { stand.dropKeys(t, testPrefix(t)) })
		b, err := NewBus(BusOptions{DSN: stand.dsn, Origin: o.Origin, KeyPrefix: testPrefix(t)})
		require.NoErrorf(t, err, "шина инстанса %q обязана открываться", o.Origin)
		t.Cleanup(func() { _ = b.Close() })
		return b
	})
}

func TestRedisClusterPresenceSatisfiesPortContract(t *testing.T) {
	stand := newClusterStand(t)

	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		prefix := testPrefix(t)
		p, err := NewPresence(PresenceOptions{
			DSN: stand.dsn, KeyPrefix: prefix, OnlineTTL: o.OnlineTTL, OnlineDelta: o.OnlineDelta, Now: o.Now,
		})
		require.NoErrorf(t, err, "реестр присутствия обязан открываться")
		t.Cleanup(func() {
			stand.dropKeys(t, prefix)
			_ = p.Close()
		})
		return p
	})
}
