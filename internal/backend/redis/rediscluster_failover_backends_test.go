//go:build backends

package redis

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

func TestRedisClusterFailoverKeepsDriversWorking(t *testing.T) {
	stand := newClusterStand(t)
	stand.requireReplicas(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { stand.dropKeys(t, prefix) })
	ctx := t.Context()
	ch := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}

	st, err := NewStore(ctx, StoreOptions{DSN: stand.dsn, KeyPrefix: prefix})
	require.NoErrorf(t, err, "хранилище обязано собираться на Redis Cluster")
	t.Cleanup(func() { _ = st.Close() })
	var before []protocol.MessageID
	for i := range 3 {
		id, perr := storestress.Publish(ctx, st, "portal", "до "+strconv.Itoa(i), 3600, ch)
		require.NoErrorf(t, perr, "партия №%d до переключения обязана фиксироваться", i)
		before = append(before, id)
	}
	recv, err := NewBus(BusOptions{DSN: stand.dsn, Origin: "host-b-1-b", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина приёмника обязана открываться")
	t.Cleanup(func() { _ = recv.Close() })
	stream, err := recv.Subscribe(ctx)
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender, err := NewBus(BusOptions{DSN: stand.dsn, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })
	first := envelope("до переключения")
	first.Seq = 1
	require.NoErrorf(t, sender.Publish(ctx, first), "публикация до переключения обязана пройти")
	got := awaitEnvelope(t, stream, "конверт до переключения")
	require.Equalf(t, uint64(1), got.Seq, "до переключения приходит конверт №1: %+v", got)
	pres, err := NewPresence(PresenceOptions{DSN: stand.dsn, KeyPrefix: prefix})
	require.NoErrorf(t, err, "присутствие обязано открываться")
	t.Cleanup(func() { _ = pres.Close() })
	require.NoErrorf(t, pres.Touch(ctx, "portal", []channel.Ref{ch}), "метка до переключения обязана ставиться")

	demoted := time.Now()
	for _, key := range stand.distinctMasters(t, st.counterKey("portal"), busStream(prefix)) {
		from, to := stand.failover(t, key)
		t.Logf("мастер слота ключа %s: %s → %s", key, from, to)
	}

	var after protocol.MessageID
	require.Eventuallyf(t, func() bool {
		after, err = storestress.Publish(ctx, st, "portal", "после", 3600, ch)
		return err == nil
	}, failoverRecovery, 100*time.Millisecond, "хранилище обязано фиксировать партии на новом мастере: %v", err)
	t.Logf("хранилище фиксирует через %s после переключения", time.Since(demoted).Round(time.Millisecond))
	assert.Positivef(t, after.Compare(before[len(before)-1]),
		"mid после переключения %s обязан быть больше выданного до него %s", after, before[len(before)-1])
	history, err := st.Since(ctx, "portal", []channel.Ref{ch}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться на новом мастере")
	require.GreaterOrEqualf(t, len(history), len(before)+1, "в истории — записанное до переключения и после")
	for i, id := range before {
		assert.Equalf(t, id.Bytes(), history[i].GetId(), "сообщение №%d до переключения в истории на месте", i)
	}

	second := envelope("после переключения")
	second.Seq = 2
	require.Eventuallyf(t, func() bool { return sender.Publish(ctx, second) == nil }, failoverRecovery,
		100*time.Millisecond, "публикация на шину обязана проходить на новом мастере")
	marks := awaitBody(t, stream, "после переключения")
	t.Logf("поток подписки после переключения: %s", strings.Join(marks, ", "))
	if slices.Contains(marks, "Broken") {
		resumed, resynced := slices.Contains(marks, "Resumed"), slices.Contains(marks, "Resync")
		assert.Truef(t, resumed || resynced, "за разрывом — Resumed или Resync, а не тишина: %v", marks)
	}
	assert.NotContainsf(t, marks, "№1", "конверт №1 не повторяется: %v", marks)

	require.Eventuallyf(t, func() bool { return pres.Touch(ctx, "portal", []channel.Ref{ch}) == nil },
		failoverRecovery, 100*time.Millisecond, "метки присутствия обязаны ставиться на новом мастере")
	online, err := pres.Online(ctx, "portal", []channel.Ref{ch})
	require.NoErrorf(t, err, "присутствие обязано читаться на новом мастере")
	assert.Equalf(t, []bool{true}, online, "метка канала видна на новом мастере")
}

// Политика задаётся до сборки клиента, чтобы не осталось проверенных соединений.
func TestRedisClusterFailoverToEvictingReplicaIsCheckedAgain(t *testing.T) {
	stand := newClusterStand(t)
	stand.requireReplicas(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { stand.dropKeys(t, prefix) })
	ctx := t.Context()
	ch := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}
	key := (&Store{prefix: prefix}).counterKey("portal")
	replica := stand.node(t, stand.replicaOf(t, stand.masterOf(t, key)))
	require.NoErrorf(t, replica.ConfigSet(ctx, "maxmemory-policy", "allkeys-lru").Err(),
		"политика реплики обязана меняться")
	t.Cleanup(func() { _ = replica.ConfigSet(context.Background(), "maxmemory-policy", "noeviction").Err() })
	logs := newLogBuffer()
	st, err := NewStore(ctx, StoreOptions{DSN: stand.dsn, KeyPrefix: prefix, Logger: logs.logger()})
	require.NoErrorf(t, err, "хранилище обязано собираться")
	t.Cleanup(func() { _ = st.Close() })

	client, ok := st.client.(*goredis.ClusterClient)
	require.Truef(t, ok, "у адреса Cluster — клиент Cluster: %T", st.client)
	require.Eventuallyf(t, func() bool {
		client.ReloadState(ctx)
		_ = client.ForEachShard(ctx, func(ctx context.Context, node *goredis.Client) error {
			return node.Ping(ctx).Err()
		})
		return logs.has(replicaEvictingRecord)
	}, failoverRecovery, 100*time.Millisecond, "соединение с репликой allkeys-* отвергнуто с записью")
	_, err = storestress.Publish(ctx, st, "portal", "до", 3600, ch)
	require.NoErrorf(t, err, "реплика allkeys-* хранилищу не отказ")

	stand.failover(t, key)

	require.Eventuallyf(t, func() bool {
		_, err = storestress.Publish(ctx, st, "portal", "после", 3600, ch)
		return errors.Is(err, errEvictingPolicy)
	}, failoverRecovery, 100*time.Millisecond, "хранилище обязано отвергать мастера с allkeys-*: %v", err)
	require.NotErrorIsf(t, err, push.ErrUncertain, "скрипт партии не уходил: исход определён: %v", err)
}

// Реплика появляется в раскладке не сразу после сборки и переключения.
func (s *clusterStand) requireReplicas(t *testing.T) {
	t.Helper()
	shards, err := s.data.ClusterShards(t.Context()).Result()
	require.NoErrorf(t, err, "раскладка кластера обязана читаться")
	replicas := 0
	for _, shard := range shards {
		replicas += len(shard.Nodes) - 1
	}
	if replicas == 0 {
		t.Skip("у кластера нет реплик: переключение — на стенде make test/redis-ha")
	}
	require.Eventuallyf(t, func() bool {
		shards, serr := s.data.ClusterShards(t.Context()).Result()
		if serr != nil {
			return false
		}
		for _, shard := range shards {
			if len(shard.Slots) > 0 && onlineReplica(shard) == "" {
				return false
			}
		}
		return true
	}, failoverRecovery, 100*time.Millisecond, "у каждого мастера кластера обязана быть реплика на связи")
}

func onlineReplica(shard goredis.ClusterShard) string {
	for _, n := range shard.Nodes {
		if n.Role == "replica" && n.Health == "online" {
			return net.JoinHostPort(n.IP, strconv.FormatInt(n.Port, 10))
		}
	}
	return ""
}

func shardMaster(shard goredis.ClusterShard) string {
	for _, n := range shard.Nodes {
		if n.Role == "master" {
			return net.JoinHostPort(n.IP, strconv.FormatInt(n.Port, 10))
		}
	}
	return ""
}

func (s *clusterStand) node(t *testing.T, addr string) *goredis.Client {
	t.Helper()
	c := goredis.NewClient(&goredis.Options{Addr: addr, Username: s.opt.Username, Password: s.opt.Password})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// Взгляды узлов на мастера могут отставать после переключения.
func (s *clusterStand) masterOf(t *testing.T, key string) string {
	t.Helper()
	slot := int64(keySlot(key))
	var master string
	require.Eventuallyf(t, func() bool {
		shards, err := s.data.ClusterShards(t.Context()).Result()
		if err != nil {
			return false
		}
		for _, shard := range shards {
			for _, r := range shard.Slots {
				if r.Start <= slot && slot <= r.End {
					master = shardMaster(shard)
					return master != "" && s.role(t, master) == "master"
				}
			}
		}
		return false
	}, failoverRecovery, 100*time.Millisecond, "у слота %d ключа %s обязан быть мастер", slot, key)
	return master
}

// Мастер узнаёт реплику первым при её подключении.
func (s *clusterStand) replicaOf(t *testing.T, master string) string {
	t.Helper()
	node := s.node(t, master)
	var replica string
	require.Eventuallyf(t, func() bool {
		shards, err := node.ClusterShards(t.Context()).Result()
		if err != nil {
			return false
		}
		for _, shard := range shards {
			if shardMaster(shard) == master {
				replica = onlineReplica(shard)
				return replica != ""
			}
		}
		return false
	}, failoverRecovery, 100*time.Millisecond, "у мастера %s обязана быть реплика на связи", master)
	return replica
}

func (s *clusterStand) role(t *testing.T, addr string) string {
	c := goredis.NewClient(&goredis.Options{Addr: addr, Username: s.opt.Username, Password: s.opt.Password})
	defer func() { _ = c.Close() }()
	role, err := c.Do(t.Context(), "ROLE").Slice()
	if err != nil || len(role) == 0 {
		return ""
	}
	name, _ := role[0].(string)
	return name
}

func (s *clusterStand) distinctMasters(t *testing.T, keys ...string) []string {
	t.Helper()
	var out []string
	seen := map[string]bool{}
	for _, key := range keys {
		if master := s.masterOf(t, key); !seen[master] {
			seen[master] = true
			out = append(out, key)
		}
	}
	return out
}

func (s *clusterStand) failover(t *testing.T, key string) (from, to string) {
	t.Helper()
	from = s.masterOf(t, key)
	to = s.replicaOf(t, from)
	master, replica := s.node(t, from), s.node(t, to)
	// WAIT подтверждает записи своего соединения в порядке репликации.
	require.Eventuallyf(t, func() bool {
		conn := master.Conn()
		defer func() { _ = conn.Close() }()
		if conn.Set(t.Context(), key+":sync", time.Now().UnixNano(), time.Minute).Err() != nil {
			return false
		}
		acked, err := conn.Do(t.Context(), "WAIT", 1, 1000).Int()
		return err == nil && acked == 1
	}, failoverRecovery, 100*time.Millisecond, "реплика %s обязана подтвердить записанное", to)
	// Redis отменяет переключение по сроку, пока реплика догоняет мастер.
	var sent time.Time
	require.Eventuallyf(t, func() bool {
		if s.role(t, to) == "master" {
			return s.role(t, from) == "slave"
		}
		if time.Since(sent) > 10*time.Second {
			sent = time.Now()
			_ = replica.Do(t.Context(), "CLUSTER", "FAILOVER").Err()
		}
		return false
	}, 2*failoverRecovery, 100*time.Millisecond, "реплика %s обязана стать мастером, а %s — репликой", to, from)
	s.requireReplicas(t)
	return from, to
}
