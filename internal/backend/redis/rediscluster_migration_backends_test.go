//go:build backends

package redis

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Перенос слота арендатора на другой мастер (ADR-0082): пока слот в
// состоянии MIGRATING, скрипт партии с ключами, часть которых есть на узле, а
// часть — нет (метка вызова всегда новая), Redis отвергает до исполнения
// ответом TRYAGAIN. Отказ определённый, и записано ничего: ни счётчик, ни
// тела. Арендатор того же слота без единого ключа получает ASK, но и новый
// мастер с ASKING отвечает TRYAGAIN: ключей у скрипта несколько, а части из
// них нет. Так до тел, не объявленных в KEYS, перенос не доходит ни на одном
// узле. После переноса ключей и смены хозяина слота партии фиксируются на
// новом мастере, mid растут дальше, история цела.
func TestRedisClusterSlotMigrationRefusesBatchWithoutWriting(t *testing.T) {
	stand := newClusterStand(t)
	stand.requireReplicas(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { stand.dropKeys(t, prefix) })
	ctx := t.Context()
	ch := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}
	st, err := NewStore(ctx, StoreOptions{DSN: stand.dsn, KeyPrefix: prefix})
	require.NoErrorf(t, err, "хранилище обязано собираться")
	t.Cleanup(func() { _ = st.Close() })
	before, err := storestress.Publish(ctx, st, "portal", "до переноса", 3600, ch)
	require.NoErrorf(t, err, "партия до переноса фиксируется")

	key := st.counterKey("portal")
	slot := keySlot(key)
	src := stand.masterOf(t, key)
	dst := stand.otherMaster(t, src)
	source, target := stand.node(t, src), stand.node(t, dst)
	srcID, err := source.ClusterMyID(ctx).Result()
	require.NoError(t, err)
	dstID, err := target.ClusterMyID(ctx).Result()
	require.NoError(t, err)
	t.Cleanup(func() { stand.finishMigration(t, slot, source, target, dst, dstID) })
	require.NoErrorf(t, target.Do(ctx, "CLUSTER", "SETSLOT", slot, "IMPORTING", srcID).Err(), "слот импортируется")
	require.NoErrorf(t, source.Do(ctx, "CLUSTER", "SETSLOT", slot, "MIGRATING", dstID).Err(), "слот переносится")
	counter, err := source.HGetAll(ctx, key).Result()
	require.NoError(t, err)
	keys, err := source.ClusterCountKeysInSlot(ctx, slot).Result()
	require.NoError(t, err)

	_, err = storestress.Publish(ctx, st, "portal", "во время переноса", 3600, ch)

	t.Logf("партия во время переноса слота %d: %v", slot, err)
	require.Errorf(t, err, "партия во время переноса слота отказывает")
	require.NotErrorIsf(t, err, push.ErrUncertain, "отказ определённый: скрипт не исполнялся: %v", err)
	after, err := source.HGetAll(ctx, key).Result()
	require.NoError(t, err)
	assert.Equalf(t, counter, after, "счётчик не сдвинулся: записано ничего")
	left, err := source.ClusterCountKeysInSlot(ctx, slot).Result()
	require.NoError(t, err)
	assert.Equalf(t, keys, left, "новых ключей в слоте на прежнем мастере нет")
	arrived, err := target.ClusterCountKeysInSlot(ctx, slot).Result()
	require.NoError(t, err)
	assert.Zerof(t, arrived, "на новом мастере ключей слота ещё нет")
	fresh := tenantInSlot(slot)
	_, err = storestress.Publish(ctx, st, fresh, "новый арендатор", 3600, ch)
	t.Logf("партия арендатора без ключей во время переноса: %v", err)
	require.Errorf(t, err, "партия арендатора %q без ключей во время переноса отказывает", fresh)
	require.NotErrorIsf(t, err, push.ErrUncertain, "отказ определённый: %v", err)
	left, err = source.ClusterCountKeysInSlot(ctx, slot).Result()
	require.NoError(t, err)
	assert.Equalf(t, keys, left, "у прежнего мастера ключей слота не прибавилось")
	arrived, err = target.ClusterCountKeysInSlot(ctx, slot).Result()
	require.NoError(t, err)
	assert.Zerof(t, arrived, "на новый мастер скрипт ничего не записал")

	stand.finishMigration(t, slot, source, target, dst, dstID)
	var next protocol.MessageID
	require.Eventuallyf(t, func() bool {
		next, err = storestress.Publish(ctx, st, "portal", "после переноса", 3600, ch)
		return err == nil
	}, failoverRecovery, 100*time.Millisecond, "после переноса партии фиксируются на новом мастере: %v", err)
	assert.Positivef(t, next.Compare(before), "mid после переноса %s больше выданного до него %s", next, before)
	history, err := st.Since(ctx, "portal", []channel.Ref{ch}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"до переноса", "после переноса"}, bodiesOf(history), "история цела и без пропуска")
}

// tenantInSlot — имя арендатора, чей хеш-тег попадает в слот slot.
func tenantInSlot(slot int) string {
	for i := 0; ; i++ {
		if name := "fresh-" + strconv.Itoa(i); keySlot("{"+name+"}") == slot {
			return name
		}
	}
}

// otherMaster — адрес мастера кластера, кроме master.
func (s *clusterStand) otherMaster(t *testing.T, master string) string {
	t.Helper()
	shards, err := s.data.ClusterShards(t.Context()).Result()
	require.NoError(t, err)
	for _, shard := range shards {
		if m := shardMaster(shard); m != "" && m != master && len(shard.Slots) > 0 {
			return m
		}
	}
	require.Failf(t, "мастер один", "у кластера нет мастера, кроме %s", master)
	return ""
}

// finishMigration переносит ключи слота с прежнего мастера на новый
// (MIGRATE) и отдаёт слот новому на обоих узлах; повторный вызов ничего не
// меняет. Контекст — context.Background(): на t.Cleanup контекст теста
// отменён.
func (s *clusterStand) finishMigration(
	t *testing.T, slot int, source, target *goredis.Client, dst, dstID string,
) {
	t.Helper()
	ctx := context.Background()
	host, port, err := net.SplitHostPort(dst)
	require.NoError(t, err)
	for {
		keys, kerr := source.ClusterGetKeysInSlot(ctx, slot, 100).Result()
		require.NoErrorf(t, kerr, "ключи переносимого слота читаются")
		if len(keys) == 0 {
			break
		}
		args := []any{"MIGRATE", host, port, "", 0, 5000, "AUTH", s.opt.Password, "KEYS"}
		for _, k := range keys {
			args = append(args, k)
		}
		require.NoErrorf(t, source.Do(ctx, args...).Err(), "ключи слота переносятся")
	}
	for _, node := range []*goredis.Client{target, source} {
		require.NoErrorf(t, node.Do(ctx, "CLUSTER", "SETSLOT", slot, "NODE", dstID).Err(), "слот отдан новому мастеру")
	}
}

// bodiesOf — тела сообщений по порядку.
func bodiesOf(msgs []*pb.OutgoingMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.GetBody()
	}
	return out
}
