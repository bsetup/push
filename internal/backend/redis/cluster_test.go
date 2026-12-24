//go:build backends

package redis

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

const (
	clusterChannel = "aa000000000000000000000000000001"

	clusterKey = "ключ подписи стенда"

	clusterArrival = 5 * time.Second
	clusterSilence = 300 * time.Millisecond

	retryCeiling = 5 * time.Second
)

func TestClusterDeliversBetweenProcesses(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })

	a := newNode(t, BusOptions{DSN: dsn, Origin: "host-a-84213-9f2c7a1b", KeyPrefix: prefix}, nil)
	b := newNode(t, BusOptions{DSN: dsn, Origin: "host-b-11111-0badc0de", KeyPrefix: prefix}, nil)
	connA, connB := a.subscribe(t), b.subscribe(t)
	waitSubscribed(t, prefix, a.origin, b.origin)

	a.publish(t, "кластерное сообщение")

	assert.Equalf(t, "кластерное сообщение", body(t, connB),
		"публикация на первом процессе обязана дойти до подписчика на втором (FR-37)")
	assert.Equalf(t, "кластерное сообщение", body(t, connA),
		"свой подписчик обязан получить сообщение при публикации, а не с шины")
	requireNoDelivery(t, connA, "конверт вернулся с шины к собственному издателю (FR-38)")
	requireNoDelivery(t, connB, "сообщение доставлено дважды")
}

func TestClusterSurvivesRedisOutage(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)
	breaks := &breakLog{}

	// Общий реестр заставил бы Resync закрыть соединения из-за второго процесса.
	registry := memory.NewPresence(memory.PresenceOptions{})
	a := newNode(t, BusOptions{
		DSN:               px.dsn(),
		Origin:            "host-a-84213-9f2c7a1b",
		KeyPrefix:         prefix,
		ReconnectDelay:    20 * time.Millisecond,
		ReconnectMaxDelay: 80 * time.Millisecond,
		OnDisconnect:      breaks.record,
	}, registry)
	b := newNode(t, BusOptions{DSN: dsn, Origin: "host-b-11111-0badc0de", KeyPrefix: prefix}, registry)
	connA, connB := a.subscribe(t), b.subscribe(t)
	waitSubscribed(t, prefix, a.origin, b.origin)

	a.publish(t, "до обрыва")
	require.Equalf(t, "до обрыва", body(t, connB), "до обрыва межинстансная доставка обязана работать")
	require.Equalf(t, "до обрыва", body(t, connA), "до обрыва локальная доставка обязана работать")

	px.Break()
	require.Eventuallyf(t, func() bool { return len(breaks.snapshot()) >= 1 }, clusterArrival, 10*time.Millisecond,
		"обрыв связи обязан доходить до подписки процесса A")

	b.publish(t, "m1")
	assert.Equalf(t, "m1", body(t, connB), "локальная доставка B не зависит от шины")
	a.publish(t, "L")
	assert.Equalf(t, "L", body(t, connA),
		"локальная доставка обязана продолжаться при недоступной шине (site/content/docs/architecture/failures.md §9)")
	requireNoDelivery(t, connA, "подписка A в разрыве: конверт B прийти не может")

	require.Eventuallyf(t, func() bool { return len(breaks.snapshot()) >= 5 }, 5*time.Second, 10*time.Millisecond,
		"обрыв связи обязан приводить к повторным попыткам подписки, а не к молчаливой остановке приёма")
	delays := breaks.snapshot()
	assert.Greaterf(t, delays[1], delays[0], "пауза между попытками обязана расти: %v", delays[:5])
	assert.Greaterf(t, delays[2], delays[1], "пауза между попытками обязана расти: %v", delays[:5])
	for i, d := range delays {
		assert.LessOrEqualf(t, d, 80*time.Millisecond,
			"пауза %d обязана упираться в потолок, а не расти бесконечно: %v", i, delays)
	}

	px.Repair()

	missed := awaitOut(connA, clusterArrival)
	require.NotNilf(t, missed, "m1, опубликованное B за разрыв, обязано дойти до подписчика A после "+
		"восстановления (ADR-0080): соединение A — %v", connA.Reason())
	connA.Release(missed)
	assert.Equalf(t, "m1", missed.Message.GetBody(), "A дочитывает за разрыв конверт B")
	assert.Equalf(t, hub.ReasonActive, connA.Reason(),
		"непрерывность потока доказана: соединение A остаётся, докачка не нужна")

	retried := awaitOut(connB, clusterArrival+retryCeiling)
	require.NotNilf(t, retried, "конверт L, отказавший у отправителя A за обрыв, обязан дойти до B повтором "+
		"после восстановления (ADR-0080): ждали %s", clusterArrival+retryCeiling)
	connB.Release(retried)
	assert.Equalf(t, "L", retried.Message.GetBody(), "до B доходит конверт, отказавший за обрыв")
	a.publish(t, "после починки")
	assert.Equalf(t, "после починки", body(t, connB), "следующий конверт A обязан дойти до B следом")
	assert.Equalf(t, "после починки", body(t, connA), "локальная доставка A после починки")
	requireNoDelivery(t, connB, "конверт L доходит до B один раз")
	requireNoDelivery(t, connA, "m1 доходит до A один раз")
	assert.Equalf(t, hub.ReasonActive, connB.Reason(),
		"у B разрыва нет: отправитель A ничего не потерял, и соединения B остаются")
	assert.Equalf(t, hub.ReasonActive, connA.Reason(), "соединение A живо и после починки")
}

type node struct {
	core   *push.Core
	tenant *tenant.Tenant
	origin string
}

func newNode(t *testing.T, o BusOptions, presence *memory.Presence) *node {
	t.Helper()
	if presence == nil {
		presence = memory.NewPresence(memory.PresenceOptions{})
	}
	require.NoErrorf(t, presence.PublishStats(t.Context(), push.ProcessStats{UID: o.Origin}),
		"запись процесса %q обязана публиковаться", o.Origin)

	bus, err := NewBus(o)
	require.NoErrorf(t, err, "шина процесса %q обязана открываться", o.Origin)
	t.Cleanup(func() { _ = bus.Close() })

	limits := clusterLimits()
	core := push.New(push.Options{
		Store: memory.NewStore(
			memory.StoreOptions{MessageTTL: limits.MessageTTL.Duration(), ChannelTTL: limits.ChannelTTL.Duration()},
		),
		Bus:      bus,
		Presence: presence,
		Origin:   o.Origin,
		Limits:   limits,
		Logger:   slog.New(slog.DiscardHandler),
	})

	done := make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	go func() {
		defer close(done)
		_ = core.Consume(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})

	reg := tenant.FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1"},
		Limits:     limits,
		TenantList: []config.Tenant{{ID: "default", Key: clusterKey, Enabled: true, Limits: limits}},
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), tenant.Selector{})
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	return &node{core: core, tenant: tn, origin: o.Origin}
}

func (n *node) subscribe(t *testing.T) *hub.Conn {
	t.Helper()
	id, err := channel.ParseID(clusterChannel)
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")

	sub, err := n.core.Subscribe(t.Context(), push.SubscribeRequest{
		Tenant: n.tenant,
		Refs:   []channel.Ref{{Private: id}},
	})
	require.NoErrorf(t, err, "подписка обязана проходить")
	t.Cleanup(func() { n.core.Unsubscribe(sub.Conn) })
	return sub.Conn
}

func (n *node) publish(t *testing.T, body string) {
	t.Helper()
	id, err := channel.ParseID(clusterChannel)
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")

	_, err = n.core.Publish(t.Context(), push.PublishRequest{
		Tenant: n.tenant,
		Trust:  push.Trusted,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{
					Receivers: []*pb.Receiver{{Id: id.Bytes(), IsPrivate: true}},
					Body:      body,
					Expiry:    60,
				}},
			}},
		}}},
	})
	require.NoErrorf(t, err, "публикация обязана проходить")
}

// До якоря подписки публикации этому процессу не доставляются.
func waitSubscribed(t *testing.T, prefix string, origins ...string) {
	t.Helper()
	raw := rawClient(t)
	for _, origin := range origins {
		require.Eventuallyf(t, func() bool { return anchors(t.Context(), raw, prefix, origin) > 0 }, clusterArrival,
			10*time.Millisecond, "в потоке шины обязан встать якорь процесса %q", origin)
	}
}

func body(t *testing.T, conn *hub.Conn) string {
	t.Helper()
	msg := awaitOut(conn, clusterArrival)
	if msg == nil {
		t.Fatalf("сообщение не пришло подписчику за %s", clusterArrival)
	}
	conn.Release(msg)
	return msg.Message.GetBody()
}

// awaitOut ждёт очередное сообщение в очереди соединения не дольше limit;
// nil — не пришло.
func awaitOut(conn *hub.Conn, limit time.Duration) *protocol.Outgoing {
	deadline := time.After(limit)
	for {
		if o := conn.Take(); o != nil {
			return o
		}
		select {
		case <-conn.Ready():
		case <-deadline:
			return nil
		}
	}
}

func requireNoDelivery(t *testing.T, conn *hub.Conn, why string) {
	t.Helper()
	if msg := awaitOut(conn, clusterSilence); msg != nil {
		t.Fatalf("подписчику доставлено сообщение %q, хотя %s", msg.Message.GetBody(), why)
	}
}

func clusterLimits() config.Limits {
	return config.Limits{
		MaxPayload:            1048576,
		MaxMessagesPerRequest: 100,
		MaxChannelsPerRequest: 100,
		MaxConnPerChannel:     100,
		MessageTTL:            config.Duration(24 * time.Hour),
		ChannelTTL:            config.Duration(24 * time.Hour),
		OnlineTTL:             config.Duration(120 * time.Second),
		OnlineDelta:           config.Duration(10 * time.Second),
	}
}

type breakLog struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (l *breakLog) record(_ int, delay time.Duration, _ error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delays = append(l.delays, delay)
}

func (l *breakLog) snapshot() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Duration(nil), l.delays...)
}
