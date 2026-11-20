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

// Партии конвейера и их исходы (ADR-0040): пока исполняется одна партия,
// группы копятся в очереди, и следующая партия забирает их все разом;
// определённый отказ партии — повтор по одному, неизвестный — исход unknown
// без рассылки.

// Группы, накопившиеся за время фиксации, уходят хранилищу одной партией, а
// расходятся в порядке очереди и mid: круг до хранилища — на партию, а не на
// сообщение, и порядок от этого не меняется (I1).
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

// Партия не больше partMessages сообщений (ADR-0040), и группа в ней не
// делится никогда: группа, не поместившаяся в остаток, уходит следующей
// партией целиком.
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

// Ядовитое сообщение (тело, которого хранилище не принимает) отказывает партии
// целиком, и ядро повторяет её по одному (retry): яд получает свой отказ, а
// соседи по партии расходятся с mid в порядке партии.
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

// Хранилище, отказывающее всем быстро и определённо, получает повтор каждого
// сообщения партии: отказ одного не повод считать отказавшими остальные, а
// время повтора ограничено бюджетом (ADR-0040). Каждое сообщение — error.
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

// Неизвестный исход фиксации партию не повторяет и не рассылает (ADR-0040).
// Повтор выдал бы тем же сообщениям новые mid, и в истории они лежали бы
// дважды; рассылать нечего, потому что mid неизвестны.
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

// panicOnDelivered — метрики, первая доставка которых паникует: так выглядит
// ошибка на пути рассылки уже зафиксированного сообщения.
type panicOnDelivered struct {
	*metricsSpy
	once sync.Once
}

func (m *panicOnDelivered) Delivered(tenant string, n int) {
	m.once.Do(func() { panic("рассылка сломалась") })
	m.metricsSpy.Delivered(tenant, n)
}

// Паника при рассылке зафиксированного сообщения — исход unknown у него
// одного: в истории оно есть, а дошло ли до подписчиков — неизвестно.
// Остальные сообщения партии расходятся дальше.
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

// panicOnce — метрики ядра, первая запись задержки хранилища которых
// паникует. Замер стоит в отложенной функции фиксации уже после её recover():
// паника в нём проходит мимо перехватов фиксации и рассылки и доходит до
// runGuarded. Другого шва между ними у конвейера нет — до вызова драйвера
// фиксация никого не зовёт.
type panicOnce struct {
	nopMetrics
	once sync.Once
}

func (p *panicOnce) StoreOp(string, time.Duration) {
	p.once.Do(func() { panic("счётчик сломался") })
}

// Паника вне фиксации и рассылки не роняет процесс и не оставляет ожидающих
// без ответа: у партии отказ, в журнале запись со стеком, конвейер идёт дальше.
// Её ловит последний рубеж, runGuarded: отказ и запись принадлежат ему, а не
// перехвату фиксации. Партия к этому моменту уже зафиксирована, но рубеж этого
// не знает и отвечает отказом, как на любую панику вне перехватов.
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

// publishBodies — батч одного запроса: по сообщению на тело приватному
// каналу.
func publishBodies(t *testing.T, bodies ...string) PublishRequest {
	t.Helper()
	req := publishBatch(t, len(bodies), 1)
	for i, m := range req.Batch.GetRequests()[0].GetIncomingMessages().GetMessages() {
		m.Body = bodies[i]
	}
	return req
}

// assertDelivered проверяет, что соединение получило ровно эти тела в этом
// порядке и с растущими mid.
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

// pickyStore — хранилище, у которого судьбу партии решает её содержимое:
// партия из нескольких сообщений, где есть тело на «!», отказывает
// определённо и сразу; одиночное сообщение ведёт себя по телу: «!яд» —
// определённый отказ, «!долго» — определённый отказ через паузу, «!висит» —
// ответа нет до срока операции, «!обрыв» — сразу неизвестный исход (обрыв
// связи на фиксации). Остальное фиксируется.
type pickyStore struct {
	*fakeStore
	slow time.Duration

	mu    sync.Mutex
	calls []int
}

// attempts — размеры партий всех вызовов Commit, включая отказавшие.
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

// Два ядовитых сообщения подряд — всё ещё ядовитые сообщения, а не
// отказывающее хранилище: повтор по одному идёт дальше, и чужие сообщения
// партии проходят (ADR-0040).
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

// Неизвестный исход посреди повтора означает, что хранилище не отвечает:
// повтор останавливается, сообщение с неизвестным исходом получает unknown, а
// неповторённый остаток — error (фиксации не было), с записью в журнале.
// Исход приходит сразу, а не по сроку ядра, иначе повтор остановил бы и
// бюджет. Журнал называет причиной хранилище, а не бюджет, даже когда драйвер
// отказал собственным сроком (retry).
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

// Повтор по одному ограничен бюджетом времени, сроком операции хранилища на
// всю фазу повтора (retry, ADR-0040). Без бюджета хранилище, отказывающее
// медленно через раз, держало бы конвейер, издателя и подписки с курсором до
// размера партии сроков операции. Время — часы пузыря synctest: на реальных
// часах порог зависит от загрузки машины, а без бюджета повтор прошёл бы все
// «!долго» подряд и вышел за порог.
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

// Каждый повтор ограничен остатком бюджета, а не полным сроком операции:
// повтор, начатый в конце бюджета, продлил бы фазу повтора ещё на срок
// операции, а для висящего хранилища это лишний срок у конвейера, издателя и
// подписок с курсором.
func TestRetryAttemptIsCappedByRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Бюджет кончается через opTimeout после начала повтора, а без потолка
		// висящий повтор кончился бы через slow+opTimeout: порог — посередине,
		// с запасом slow/2 в обе стороны.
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
