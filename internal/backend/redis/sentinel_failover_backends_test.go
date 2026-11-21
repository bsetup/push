//go:build backends

package redis

import (
	"context"
	"errors"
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

// failoverRecovery — сколько ждать, пока драйвер вернётся к работе после
// понижения прежнего мастера: пауза переподключения шины удваивается от 0,5 с
// (bus.go), а клиент failover уходит со старого мастера по объявлению
// Sentinel.
const failoverRecovery = 30 * time.Second

// Переключение мастера (SENTINEL FAILOVER) драйвер переживает без
// перезапуска (ADR-0081). Хранилище фиксирует партии на новом мастере, и mid
// растут дальше выданных до переключения: счётчик реплицирован; история до
// переключения читается. Шина доставляет конверт, опубликованный после
// переключения, без повтора и разрыва номеров. Чтение потока go-redis обычно
// переносит на новый мастер незаметно, и непрерывность доказывает следующая
// страница XRANGE от позиции; если же чтение порвалось, за разрывом —
// Resumed или Resync, когда позиция не дошла до реплики (ADR-0080), а не
// тишина. Присутствие ставит метки на новом мастере. Перед переключением
// реплика подтверждает всё записанное (WAIT): потеря хвоста при асинхронной
// репликации — остаточный случай ADR-0081, а не предмет теста.
func TestSentinelFailoverKeepsDriversWorking(t *testing.T) {
	stand := newSentinelStand(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeysOn(t, stand.data, prefix) })
	ctx := t.Context()
	ch := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}

	st, err := NewStore(ctx, StoreOptions{DSN: stand.dsn, KeyPrefix: prefix})
	require.NoErrorf(t, err, "хранилище обязано собираться через Sentinel")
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
	sender := newSentinelSender(t, stand, prefix)
	first := envelope("до переключения")
	first.Seq = 1
	require.NoErrorf(t, sender.Publish(ctx, first), "публикация до переключения обязана пройти")
	got := awaitEnvelope(t, stream, "конверт до переключения")
	require.Equalf(t, uint64(1), got.Seq, "до переключения приходит конверт №1: %+v", got)

	pres, err := NewPresence(PresenceOptions{DSN: stand.dsn, KeyPrefix: prefix})
	require.NoErrorf(t, err, "присутствие обязано открываться")
	t.Cleanup(func() { _ = pres.Close() })
	require.NoErrorf(t, pres.Touch(ctx, "portal", []channel.Ref{ch}), "метка до переключения обязана ставиться")

	stand.synced(t, stand.node(t, stand.master(t)))
	from, to := stand.failover(t)
	demoted := time.Now()
	t.Logf("мастер %s → %s", from, to)

	var after protocol.MessageID
	require.Eventuallyf(t, func() bool {
		after, err = storestress.Publish(ctx, st, "portal", "после", 3600, ch)
		return err == nil
	}, failoverRecovery, 100*time.Millisecond, "хранилище обязано фиксировать партии на новом мастере: %v", err)
	t.Logf("хранилище фиксирует через %s после понижения прежнего мастера", time.Since(demoted).Round(time.Millisecond))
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
	t.Logf("поток подписки после переключения: %s; через %s", strings.Join(marks, ", "),
		time.Since(demoted).Round(time.Millisecond))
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

// newSentinelSender — шина издателя на стенде Sentinel.
func newSentinelSender(t *testing.T, stand *sentinelStand, prefix string) *Bus {
	t.Helper()
	b, err := NewBus(BusOptions{DSN: stand.dsn, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// awaitBody читает поток подписки, пока не придёт конверт с телом body, —
// живьём или в пачке Resumed, — и отвечает тем, что пришло до него: отметки
// по именам и конверты по номерам («№2»).
func awaitBody(t *testing.T, stream <-chan push.Envelope, body string) []string {
	t.Helper()
	var seen []string
	deadline := time.After(failoverRecovery)
	for {
		select {
		case env, ok := <-stream:
			require.Truef(t, ok, "поток подписки закрылся до конверта %q: %v", body, seen)
			switch {
			case env.Broken:
				seen = append(seen, "Broken")
			case env.Resync:
				seen = append(seen, "Resync")
			case env.Resumed:
				seen = append(seen, "Resumed")
				for _, m := range env.Missed {
					if m.Message.GetBody() == body {
						return seen
					}
					seen = append(seen, "№"+strconv.FormatUint(m.Seq, 10))
				}
			case env.Message.GetBody() == body:
				return seen
			default:
				seen = append(seen, "№"+strconv.FormatUint(env.Seq, 10))
			}
		case <-deadline:
			require.Failf(t, "конверт не пришёл", "конверт %q не пришёл за %s: %v", body, failoverRecovery, seen)
		}
	}
}

// Мастер после переключения — другой сервер со своей политикой вытеснения, и
// драйвер спрашивает её заново (ADR-0081): реплику с allkeys-lru, ставшую
// мастером, хранилище отвергает так же, как при старте, — до перезапуска,
// — а шина предупреждает (ADR-0080, решение (г)). Политика — настройка
// узла, а не данные: репликой не передаётся.
func TestSentinelFailoverToEvictingMasterIsCheckedAgain(t *testing.T) {
	stand := newSentinelStand(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeysOn(t, stand.data, prefix) })
	ctx := t.Context()
	ch := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}
	replica := stand.replica(t)
	require.NoErrorf(t, replica.ConfigSet(ctx, "maxmemory-policy", "allkeys-lru").Err(),
		"политика реплики обязана меняться")
	t.Cleanup(func() { _ = replica.ConfigSet(context.Background(), "maxmemory-policy", "noeviction").Err() })
	logs := newLogBuffer()

	st, err := NewStore(ctx, StoreOptions{DSN: stand.dsn, KeyPrefix: prefix, Logger: logs.logger()})
	require.NoErrorf(t, err, "хранилище на мастере с noeviction обязано собираться")
	t.Cleanup(func() { _ = st.Close() })
	_, err = storestress.Publish(ctx, st, "portal", "до", 3600, ch)
	require.NoErrorf(t, err, "партия до переключения обязана фиксироваться")
	b, err := NewBus(BusOptions{DSN: stand.dsn, Origin: "host-a-1-a", KeyPrefix: prefix, Logger: logs.logger()})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	require.NoErrorf(t, b.Publish(ctx, envelope("до")), "публикация до переключения обязана пройти")
	require.Falsef(t, logs.has(evictingBusPolicyRecord), "у мастера noeviction — предупреждать не о чем")

	stand.synced(t, stand.node(t, stand.master(t)))
	stand.failover(t)

	require.Eventuallyf(t, func() bool {
		_, err = storestress.Publish(ctx, st, "portal", "после", 3600, ch)
		return errors.Is(err, errEvictingPolicy)
	}, failoverRecovery, 100*time.Millisecond, "хранилище обязано отвергать мастера с allkeys-*: %v", err)
	require.ErrorContainsf(t, err, "allkeys-lru", "отказ называет политику: %v", err)
	require.NotErrorIsf(t, err, push.ErrUncertain, "скрипт партии не уходил: исход определён: %v", err)
	require.Eventuallyf(t, func() bool {
		_ = b.Publish(ctx, envelope("после"))
		return logs.has(evictingBusPolicyRecord)
	}, failoverRecovery, 100*time.Millisecond, "шина обязана предупредить о политике нового мастера")
	assert.Equalf(t, 1, logs.count(evictingBusPolicyRecord), "предупреждение — одно на смену политики")
}

// replica — клиент первой годной реплики, как её называет Sentinel.
func (s *sentinelStand) replica(t *testing.T) *goredis.Client {
	t.Helper()
	var addr string
	require.Eventuallyf(t, func() bool {
		replicas, err := s.sentinel(t).Replicas(t.Context(), s.opt.MasterName).Result()
		for _, r := range replicas {
			if err == nil && !strings.Contains(r["flags"], "down") && !strings.Contains(r["flags"], "disconnected") {
				addr = r["ip"] + ":" + r["port"]
				return true
			}
		}
		return false
	}, failoverRecovery, 100*time.Millisecond, "Sentinel обязан знать годную реплику")
	return s.node(t, addr)
}
