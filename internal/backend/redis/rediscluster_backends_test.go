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

// Драйвер на Redis Cluster (ADR-0082); адрес — в TEST_REDIS_CLUSTER_DSN.
// Одноузловой кластер — make test/redis-cluster (job backends): все слоты на
// одном узле, и CROSSSLOT он ловит так же, как кластер из многих, — проверка
// идёт по слоту, а не по узлу. Кластер из трёх мастеров с репликами — make
// test/redis-ha: там же переключение (rediscluster_failover_backends_test.go).

// clusterEnv — переменная с адресом Redis Cluster (docs/development/testing.md §5).
const clusterEnv = "TEST_REDIS_CLUSTER_DSN"

// clusterStand — кластер глазами теста: адрес драйвера и клиент Cluster в
// обход драйвера.
type clusterStand struct {
	dsn  string
	opt  *goredis.ClusterOptions
	data *goredis.ClusterClient
}

// newClusterStand отдаёт кластер или пропускает тест без адреса.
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

// dropKeys удаляет ключи теста на каждом мастере: KEYS видит только свой
// узел, а DEL ключей разных слотов одной командой кластер отверг бы
// (CROSSSLOT), поэтому ключи удаляются по одному конвейером узла.
// Контекст — context.Background(): на t.Cleanup контекст теста отменён.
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

// Драйвер проходит контрактный набор порта Store (NFR-10) на Redis Cluster:
// скрипт партии, докачка и сборка мусора одного арендатора — в его слоте.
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

// Драйвер проходит контрактный набор порта Bus на Redis Cluster: поток — один
// ключ в слоте {bus}, у чтения — свой клиент Cluster на одно соединение с
// узлом.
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

// Драйвер проходит контрактный набор порта Presence на Redis Cluster: метки
// арендатора — в его слоте, реестр процессов — в слоте {proc}.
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
