package push

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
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

// Партия не больше тысячи сообщений, и группа в ней не делится никогда:
// группа, не поместившаяся в остаток, уходит следующей партией целиком.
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

// Ядовитое сообщение — тело, которого хранилище не принимает, — отказывает
// партии целиком, и ядро повторяет её по одному: яд получает свой отказ, а
// соседи по партии расходятся с mid в прежнем порядке.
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

// Два отказа повтора подряд — уже не яд, а хранилище, отказывающее всем:
// повтор останавливается, и остаток партии теряется сразу, а не ждёт срока
// операции на каждом сообщении (ADR-0040).
func TestRetryStopsAfterTwoConsecutiveFailures(t *testing.T) {
	store := newFakeStore()
	store.commitErr = errors.New("хранилище отказывает всем")
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Metrics: spy, Logger: sink.logger()})

	_, err := core.Publish(t.Context(), publishBatch(t, 5, 1))

	require.Errorf(t, err, "потерянные сообщения обязаны дойти до ожидающего отказом")
	assert.Equalf(t, []int{5, 1, 1}, store.partitions(), "после двух отказов подряд повтор останавливается")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishError, PublishError, PublishError, PublishError, PublishError}, published,
		"каждое сообщение партии — исход error")
	assert.Containsf(t, sink.String(), "остановлен", "журнал называет остановку повтора")
}

// Неизвестный исход фиксации партию не повторяет — повтор выдал бы тем же
// сообщениям новые mid, и в истории они лежали бы дважды, — и не рассылает:
// mid неизвестны (ADR-0040).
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
	assert.Emptyf(t, conn.Out(), "без известного mid рассылать нечего")
	assert.Containsf(t, sink.String(), "исход фиксации неизвестен", "журнал называет исход неизвестным")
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
}

// panicOnce — счётчики процесса, первый вызов которых паникует: паника вне
// фиксации и рассылки.
type panicOnce struct{ once sync.Once }

func (p *panicOnce) Message(string) { p.once.Do(func() { panic("счётчик сломался") }) }

// Паника вне фиксации и рассылки не роняет процесс и не оставляет ожидающих
// без ответа: у партии отказ, в журнале запись со стеком, конвейер идёт дальше.
func TestPanicOutsideCommitAndDeliveryKeepsLineRunning(t *testing.T) {
	sink := &logSink{}
	core := newCore(t, Options{Counters: &panicOnce{}, Logger: sink.logger()})

	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"паника заклинила конвейер")
	require.Errorf(t, err, "группа, на которой упало исполнение, обязана получить отказ")
	err = outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"после паники конвейер встал")
	require.NoErrorf(t, err, "следующая публикация арендатора обязана пройти")
	assert.Containsf(t, sink.String(), "счётчик сломался", "запись о панике несёт её значение")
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
	assert.Emptyf(t, conn.Out(), "лишних доставок нет")
}
