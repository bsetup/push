package push

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
)

func TestQueuedGroupsAreCommittedAsOnePartition(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	waits := []<-chan error{runAsync(context.Background(), core, publishBodies(t, "a"))}
	<-store.held
	queued := 1
	for _, bodies := range [][]string{{"b1", "b2"}, {"c"}, {"d1", "d2", "d3"}} {
		waits = append(waits, runAsync(context.Background(), core, publishBodies(t, bodies...)))
		queued += len(bodies)
		spy.waitQueued(t, testTenant(t).ID, queued)
	}

	store.open()
	for i, w := range waits {
		require.NoErrorf(t, <-w, "группа %d обязана исполниться", i)
	}
	assert.Equalf(t, []int{1, 6}, store.partitions(),
		"три группы, накопившиеся за время первой фиксации, обязаны уйти одной партией")
	assertDelivered(t, conn, "a", "b1", "b2", "c", "d1", "d2", "d3")
}

func TestPartitionRespectsLimitAndNeverSplitsGroup(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Metrics: spy})

	waits := []<-chan error{runAsync(context.Background(), core, publishBatch(t, 1, 1))}
	<-store.held
	queued := 1
	for _, size := range []int{100, 100, 100, 100, 100, 100, 100, 100, 100, 60, 100} {
		waits = append(waits, runAsync(context.Background(), core, publishBatch(t, size, 1)))
		queued += size
		spy.waitQueued(t, testTenant(t).ID, queued)
	}

	store.open()
	for i, w := range waits {
		require.NoErrorf(t, <-w, "группа %d обязана исполниться", i)
	}
	assert.Equalf(t, []int{1, 960, 100}, store.partitions(),
		"группа из ста сообщений не дробится, чтобы добить партию до тысячи")
}

func TestPoisonMessageDoesNotTakeNeighbours(t *testing.T) {
	store := newFakeStore()
	store.reject = func(d Draft) error {
		if d.Message.GetBody() == "яд" {
			return errors.New("тело не принято хранилищем")
		}
		return nil
	}
	spy := &metricsSpy{}
	sink := &logSink{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy, Logger: sink.logger()})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), publishBodies(t, "до", "яд", "после"))

	require.Errorf(t, err, "ожидающий узнаёт, что сообщение его батча потеряно")
	assert.Equalf(t, []int{3, 1, 1, 1}, store.partitions(), "отказавшая партия повторяется по одному сообщению")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishOK, PublishError, PublishOK}, published,
		"яд — потерян, соседи — разосланы")
	assertDelivered(t, conn, "до", "после")
	assert.Containsf(t, sink.String(), "повтор по одному", "журнал называет повтор партии")
}

func TestRetryThroughDefiniteFailuresLosesEachSeparately(t *testing.T) {
	store := newFakeStore()
	store.commitErr = errors.New("хранилище отказывает всем")
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Metrics: spy, Logger: sink.logger()})

	_, err := core.Publish(t.Context(), publishBatch(t, 5, 1))

	require.Errorf(t, err, "потерянные сообщения обязаны дойти до ожидающего отказом")
	assert.Equalf(t, []int{5, 1, 1, 1, 1, 1}, store.partitions(), "определённые отказы повтор не останавливают")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishError, PublishError, PublishError, PublishError, PublishError}, published,
		"каждое сообщение партии — исход error")
	assert.Containsf(t, sink.String(), "повтор по одному", "журнал называет повтор партии")
}

func TestUncertainPartitionIsNeitherRetriedNorDelivered(t *testing.T) {
	store := newFakeStore()
	store.commitErr = fmt.Errorf("%w: ответ на COMMIT потерян", ErrUncertain)
	spy := &metricsSpy{}
	sink := &logSink{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy, Logger: sink.logger()})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), publishBatch(t, 3, 1))

	require.ErrorIsf(t, err, ErrUncertain, "ожидающий узнаёт, что исход неизвестен")
	assert.Equalf(t, []int{3}, store.partitions(), "партия с неизвестным исходом не повторяется")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishUnknown, PublishUnknown, PublishUnknown}, published,
		"каждое сообщение партии — исход unknown")
	assert.Zerof(t, conn.Queued(), "без известного mid рассылать нечего")
	assert.Containsf(t, sink.String(), "исход фиксации неизвестен", "журнал называет исход неизвестным")
	assert.NotContainsf(
		t,
		sink.String(),
		`mid=""`,
		"mid партии с неизвестным исходом неизвестен — пустого атрибута в записи нет",
	)
}

type panicOnDelivered struct {
	*metricsSpy
	once sync.Once
}

func (m *panicOnDelivered) Delivered(tenant string, n int) {
	m.once.Do(func() { panic("рассылка сломалась") })
	m.metricsSpy.Delivered(tenant, n)
}

func TestPanicDuringDeliveryIsUnknownOnlyForThatMessage(t *testing.T) {
	spy := &metricsSpy{}
	sink := &logSink{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h, Metrics: &panicOnDelivered{metricsSpy: spy}, Logger: sink.logger()})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), publishBodies(t, "первое", "второе"))

	require.Errorf(t, err, "ожидающий узнаёт, что исход одного из сообщений неизвестен")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishUnknown, PublishOK}, published,
		"упавшее на рассылке — unknown, следующее — ok")
	assertDelivered(t, conn, "первое", "второе")
	assert.Containsf(t, sink.String(), "рассылка сломалась", "запись о панике несёт её значение")
	assert.Regexpf(t, `исход фиксации неизвестен.* mid=\d{26}`, sink.String(),
		"зафиксированное сообщение с неизвестной судьбой рассылки журнал называет по mid")
}

// Замер после recover пропускает панику к runGuarded.
type panicOnce struct {
	nopMetrics
	once sync.Once
}

func (p *panicOnce) StoreOp(string, time.Duration) {
	p.once.Do(func() { panic("счётчик сломался") })
}

func TestPanicOutsideCommitAndDeliveryKeepsLineRunning(t *testing.T) {
	sink := &logSink{}
	core := newCore(t, Options{Metrics: &panicOnce{}, Logger: sink.logger()})

	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"паника заклинила конвейер")
	require.ErrorContainsf(t, err, "паника при исполнении партии",
		"группа, на которой упало исполнение, обязана получить отказ последнего рубежа")
	err = outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"после паники конвейер встал")
	require.NoErrorf(t, err, "следующая публикация арендатора обязана пройти")

	log := sink.String()
	assert.Containsf(t, log, "исполнение публикации упало с паникой", "запись о панике — runGuarded: %s", log)
	assert.NotContainsf(t, log, "фиксация партии упала с паникой",
		"паника обязана пройти мимо перехвата фиксации, иначе случай не проверяет runGuarded: %s", log)
	assert.Containsf(t, log, "счётчик сломался", "запись о панике несёт её значение")
}

func publishBodies(t *testing.T, bodies ...string) PublishRequest {
	t.Helper()
	req := publishBatch(t, len(bodies), 1)
	for i, m := range req.Batch.GetRequests()[0].GetIncomingMessages().GetMessages() {
		m.Body = bodies[i]
	}
	return req
}

func assertDelivered(t *testing.T, conn *hub.Conn, bodies ...string) {
	t.Helper()
	var got []string
	var last protocol.MessageID
	for range bodies {
		m := receive(t, conn)
		got = append(got, m.GetBody())
		id, err := protocol.MessageIDFromBytes(m.GetId())
		require.NoErrorf(t, err, "mid доставленного сообщения обязан разбираться")
		assert.Positivef(t, id.Compare(last), "mid растут в порядке доставки: %s после %s", id, last)
		last = id
	}
	assert.Equalf(t, strings.Join(bodies, ","), strings.Join(got, ","), "доставлены ровно эти сообщения и в этом порядке")
	assert.Zerof(t, conn.Queued(), "лишних доставок нет")
}

type pickyStore struct {
	*fakeStore
	slow time.Duration

	mu    sync.Mutex
	calls []int
}

func (s *pickyStore) attempts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.calls...)
}

func (s *pickyStore) Commit(ctx context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	s.mu.Lock()
	s.calls = append(s.calls, len(drafts))
	s.mu.Unlock()
	if len(drafts) > 1 {
		for _, d := range drafts {
			if strings.HasPrefix(d.Message.GetBody(), "!") {
				return nil, errors.New("партия отвергнута хранилищем")
			}
		}
		return s.fakeStore.Commit(ctx, tn, drafts)
	}
	switch drafts[0].Message.GetBody() {
	case "!яд":
		return nil, errors.New("тело не принято хранилищем")
	case "!долго":
		select {
		case <-time.After(s.slow):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, errors.New("отказ после долгого ожидания блокировки")
	case "!висит":
		<-ctx.Done()
		return nil, ctx.Err()
	case "!обрыв":
		return nil, fmt.Errorf("%w: обрыв связи на фиксации", ErrUncertain)
	case "!срок":
		// Собственный срок драйвера, истёкший раньше срока операции ядра.
		return nil, fmt.Errorf("срок соединения истёк: %w", context.DeadlineExceeded)
	}
	return s.fakeStore.Commit(ctx, tn, drafts)
}

func TestTwoPoisonMessagesInARowDoNotTakeNeighbours(t *testing.T) {
	store := &pickyStore{fakeStore: newFakeStore()}
	spy := &metricsSpy{}
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), publishBodies(t, "до", "!яд", "!яд", "после", "в конце"))

	require.Errorf(t, err, "ожидающий узнаёт, что сообщения его батча потеряны")
	assert.Equalf(t, []int{5, 1, 1, 1, 1, 1}, store.attempts(), "повтор по одному проходит всю партию")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishOK, PublishError, PublishError, PublishOK, PublishOK}, published,
		"два ядовитых — потеряны, соседи — разосланы")
	assertDelivered(t, conn, "до", "после", "в конце")
}

func TestRetryStopsAtUnknownOutcome(t *testing.T) {
	for _, body := range []string{"!обрыв", "!срок"} {
		t.Run(body, func(t *testing.T) {
			store := &pickyStore{fakeStore: newFakeStore()}
			spy := &metricsSpy{}
			sink := &logSink{}
			core := newCore(t, Options{Store: store, StoreTimeout: time.Second, Metrics: spy, Logger: sink.logger()})

			_, err := core.Publish(t.Context(), publishBodies(t, "a", body, "b", "c"))

			require.Errorf(t, err, "ожидающий узнаёт об отказе")
			assert.Equalf(t, []int{4, 1, 1}, store.attempts(), "после неизвестного исхода повтор не идёт дальше")
			published, _, _, _ := spy.snapshot()
			assert.Equalf(t, []string{PublishOK, PublishUnknown, PublishError, PublishError}, published,
				"оборванное — unknown, неповторённый остаток — error")
			assert.Containsf(t, sink.String(), "остановлен", "журнал называет остановку повтора")
			assert.NotContainsf(t, sink.String(), "бюджет",
				"повтор остановил неизвестный исход, а не бюджет: до конца бюджета %s было далеко", time.Second)
		})
	}
}

func TestRetryFitsTimeBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const opTimeout = 120 * time.Millisecond
		store := &pickyStore{fakeStore: newFakeStore(), slow: 50 * time.Millisecond}
		spy := &metricsSpy{}
		sink := &logSink{}
		core := newCore(t, Options{Store: store, StoreTimeout: opTimeout, Metrics: spy, Logger: sink.logger()})
		var bodies []string
		for i := range 10 {
			bodies = append(bodies, "!долго", fmt.Sprintf("ok%d", i))
		}

		start := time.Now()
		_, err := core.Publish(t.Context(), publishBodies(t, bodies...))
		elapsed := time.Since(start)

		require.Errorf(t, err, "ожидающий узнаёт об отказе")
		assert.Lessf(
			t,
			elapsed,
			3*opTimeout,
			"партия с повтором укладывается в срок операции и бюджет повтора, прошло %s",
			elapsed,
		)
		assert.Lessf(
			t,
			len(store.attempts()),
			1+len(bodies),
			"бюджет исчерпан раньше, чем повторена вся партия: %v",
			store.attempts(),
		)
		published, _, _, _ := spy.snapshot()
		assert.Lenf(t, published, len(bodies), "исход есть у каждого сообщения партии")
		assert.Equalf(t, PublishError, published[len(published)-1], "неповторённый остаток — error")
		assert.Containsf(t, sink.String(), "бюджет", "журнал называет исчерпанный бюджет повтора")
	})
}

func TestRetryAttemptIsCappedByRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Порог посередине между opTimeout и slow+opTimeout.
		const (
			opTimeout = 400 * time.Millisecond
			slow      = 300 * time.Millisecond
			threshold = opTimeout + slow/2
		)
		store := &pickyStore{fakeStore: newFakeStore(), slow: slow}
		spy := &metricsSpy{}
		sink := &logSink{}
		core := newCore(t, Options{Store: store, StoreTimeout: opTimeout, Metrics: spy, Logger: sink.logger()})

		start := time.Now()
		_, err := core.Publish(t.Context(), publishBodies(t, "!долго", "!висит", "после"))
		elapsed := time.Since(start)

		require.Errorf(t, err, "ожидающий узнаёт об отказе")
		assert.Lessf(t, elapsed, threshold,
			"висящий повтор в конце бюджета обязан кончиться вместе с бюджетом %s, а не через полный срок операции: прошло %s",
			opTimeout, elapsed)
		published, _, _, _ := spy.snapshot()
		assert.Equalf(t, []string{PublishError, PublishUnknown, PublishError}, published,
			"медленный отказ — error, обрезанный бюджетом — unknown, остаток — error")
		assert.Containsf(
			t,
			sink.String(),
			"бюджет",
			"повтор, обрезанный остатком бюджета, журнал называет исчерпанием бюджета",
		)
	})
}
