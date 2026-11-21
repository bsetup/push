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
	// Канал подписки обоих процессов теста.
	clusterChannel = "aa000000000000000000000000000001"

	// Ключ подписи арендатора: байты строки как есть (FR-04).
	clusterKey = "ключ подписи стенда"

	// Сколько ждать доставки, которая обязана состояться, и сколько —
	// убеждаясь, что доставки нет.
	clusterArrival = 5 * time.Second
	clusterSilence = 300 * time.Millisecond
)

// Публикация на одном процессе доходит до подписчика на другом (FR-37) и не
// приходит второй раз подписчику самого издателя (FR-38): своим соединениям
// процесс разослал её при публикации, а конверт, вернувшийся с шины,
// отбрасывается.
func TestClusterDeliversBetweenProcesses(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)

	a := newNode(t, BusOptions{DSN: dsn, Origin: "host-a-84213-9f2c7a1b", KeyPrefix: prefix}, nil)
	b := newNode(t, BusOptions{DSN: dsn, Origin: "host-b-11111-0badc0de", KeyPrefix: prefix}, nil)
	connA, connB := a.subscribe(t), b.subscribe(t)
	waitSubscribed(t, prefix, 2)

	a.publish(t, "кластерное сообщение")

	assert.Equalf(t, "кластерное сообщение", body(t, connB),
		"публикация на первом процессе обязана дойти до подписчика на втором (FR-37)")
	assert.Equalf(t, "кластерное сообщение", body(t, connA),
		"свой подписчик обязан получить сообщение при публикации, а не с шины")
	requireNoDelivery(t, connA, "конверт вернулся с шины к собственному издателю (FR-38)")
	requireNoDelivery(t, connB, "сообщение доставлено дважды")
}

// Обрыв связи с Redis не отменяет локальную доставку: подписчик того же
// процесса получает сообщение, а доставка между процессами возобновляется
// переподключением с растущей до потолка паузой (docs/architecture.md §9).
// После восстановления подписки соединения процесса A снимаются с причиной
// ReasonResync (ADR-0044). Снимаются и соединения B, чья подписка не
// прерывалась: конверт «во время обрыва» потерян у отправителя A, его номер
// израсходован, и на следующем конверте A процесс B видит разрыв номеров
// (ADR-0080). Клиент, переподключившийся к B, получает новое живьём.
func TestClusterSurvivesRedisOutage(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	px := newProxy(t, dsn)
	breaks := &breakLog{}

	// Реестр процессов у узлов общий, как в бою: процесс A снимает соединения
	// после разрыва, только если видит в нём другой процесс (ADR-0044).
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
	waitSubscribed(t, prefix, 2)

	a.publish(t, "до обрыва")
	require.Equalf(t, "до обрыва", body(t, connB), "до обрыва межинстансная доставка обязана работать")
	require.Equalf(t, "до обрыва", body(t, connA), "до обрыва локальная доставка обязана работать")

	px.Break()

	a.publish(t, "во время обрыва")
	assert.Equalf(t, "во время обрыва", body(t, connA),
		"локальная доставка обязана продолжаться при недоступной шине (docs/architecture.md §9)")
	requireNoDelivery(t, connB, "шина в обрыве: межинстансной доставки быть не может")

	// Пять попыток: потолок паузы виден с четвёртой. Паузы 20, 40, 80 мс, а
	// дальше 80 вместо 160.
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

	require.Eventuallyf(t, func() bool {
		a.publish(t, "после починки")
		return connB.Reason() == hub.ReasonResync
	}, 10*time.Second, 10*time.Millisecond,
		"конверт «во время обрыва» потерян у отправителя A: на следующем конверте A процесс B обязан "+
			"увидеть разрыв номеров и снять соединения арендатора (ADR-0080)")

	// Клиент переподключается к B, как после 1012; соединение, снятое
	// следующим разрывом (отказ отправителя A, пока связь налаживается),
	// переподключается снова.
	var again *hub.Conn
	require.Eventuallyf(t, func() bool {
		if again == nil || again.Reason() != hub.ReasonActive {
			again = b.subscribe(t)
		}
		a.publish(t, "после починки")
		msg := awaitOut(again, 50*time.Millisecond)
		if msg == nil {
			return false
		}
		again.Release(msg)
		return msg.Message.GetBody() == "после починки"
	}, 10*time.Second, 10*time.Millisecond,
		"после восстановления связи межинстансная доставка обязана возобновиться сама")

	// Конверты, опубликованные за разрыв, процессу A не пришли, и клиенты
	// докачивают пропущенное по курсору.
	require.Eventuallyf(t, func() bool { return connA.Reason() == hub.ReasonResync }, 10*time.Second, 10*time.Millisecond,
		"после восстановления подписки локальное соединение процесса A обязано быть снято причиной ReasonResync, сейчас %v",
		connA.Reason())
}

// node — процесс кластера в пределах теста: своё ядро, свой реестр соединений
// и своя шина. С соседом у него общие Redis и, если передан, драйвер
// Presence; при nil у узла свой.
type node struct {
	core   *push.Core
	tenant *tenant.Tenant
}

func newNode(t *testing.T, o BusOptions, presence *memory.Presence) *node {
	t.Helper()
	if presence == nil {
		presence = memory.NewPresence(memory.PresenceOptions{})
	}
	// Запись процесса — та, что в бою публикует фоновый цикл статистики.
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

	// Приём с шины — то же, что делает internal/app: без него конверт соседа
	// никуда не попадёт.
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

	return &node{core: core, tenant: tn}
}

// subscribe подписывает соединение на общий канал теста.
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

// publish публикует сообщение доверенным маршрутом.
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
	// Отказ шины публикацию не проваливает, он виден только в логе
	// (docs/architecture.md §9): публикация во время обрыва проходит.
	require.NoErrorf(t, err, "публикация обязана проходить")
}

// waitSubscribed ждёт, пока на канал шины встанут все процессы теста. Подписку
// открывает Consume в своей горутине, а публикация раньше неё теряется: у
// pub/sub нет хранения.
func waitSubscribed(t *testing.T, prefix string, want int64) {
	t.Helper()
	c := rawClient(t)
	name := busChannel(prefix)
	require.Eventuallyf(t, func() bool {
		counts, err := c.PubSubNumSub(t.Context(), name).Result()
		return err == nil && counts[name] == want
	}, clusterArrival, 10*time.Millisecond,
		"на канал шины %q обязаны встать %d процесса", name, want)
}

// body дожидается сообщения соединения и отдаёт его тело.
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

// requireNoDelivery убеждается, что соединению ничего не доставили.
func requireNoDelivery(t *testing.T, conn *hub.Conn, why string) {
	t.Helper()
	if msg := awaitOut(conn, clusterSilence); msg != nil {
		t.Fatalf("подписчику доставлено сообщение %q, хотя %s", msg.Message.GetBody(), why)
	}
}

// clusterLimits — умолчания FR-33: с нулевыми лимитами батч не прошёл бы
// проверку.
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

// breakLog собирает паузы между попытками переподключения через OnDisconnect,
// к которому в бою подключена метрика разрывов шины (NFR-16): рост паузы виден
// без секундомера.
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
