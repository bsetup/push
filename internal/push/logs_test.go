package push

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Журнал отказов ядра: долгий отказ хранилища или шины не заливает журнал
// записью на каждую публикацию, а текст ошибки не повторяет одно и то же
// дважды (П6-12). Метрики считают каждое событие — прореживается только журнал.

// failingStore отказывает каждой фиксации так же, как отказывают драйверы:
// их текст сам называет операцию и арендатора.
type failingStore struct{ *fakeStore }

func (s *failingStore) Commit(_ context.Context, tn string, _ []Draft) ([]protocol.MessageID, error) {
	return nil, fmt.Errorf("запись партии арендатора %q: диск полон", tn)
}

// Хранилище, отказывающее каждой публикации, оставляет в журнале одну запись
// на окно прореживания — с числом подавленных в следующей, — а метрика
// считает каждую потерянную публикацию (NFR-13). Текст ошибки в записи не
// повторяет арендатора: он уже назван атрибутом, а драйвер называет его сам.
func TestStoreOutageIsLoggedOnceButEachLossIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: &failingStore{fakeStore: newFakeStore()}, Metrics: spy, Logger: sink.logger()})

	const publications = 10
	for i := range publications {
		_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
		require.Errorf(t, err, "публикация %d обязана отказать: хранилище недоступно", i)
	}

	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, publications, countOf(published, PublishError),
		"каждая потерянная публикация обязана считаться метрикой, получено %v", published)
	log := sink.String()
	assert.Equalf(t, 1, strings.Count(log, "публикация потеряна"),
		"%d потерь подряд обязаны дать одну запись в журнале, журнал: %s", publications, log)
	assert.Equalf(t, 1, strings.Count(log, "арендатора"),
		"текст ошибки не повторяет арендатора дважды — его называет драйвер, журнал: %s", log)
}

// failingBus отказывает каждой публикации конверта.
type failingBus struct{ *fakeBus }

func (b *failingBus) Publish(context.Context, ...Envelope) error {
	return errors.New("шина недоступна")
}

// Недоступная шина — отказ на каждый конверт: журнал получает одну запись на
// окно, метрика отказов шины — каждый конверт.
func TestBusOutageIsLoggedOnceButEachEnvelopeIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Bus: &failingBus{fakeBus: newFakeBus()}, Metrics: spy, Logger: sink.logger()})

	const publications = 10
	for i := range publications {
		_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
		require.NoErrorf(t, err, "публикация %d исполняется и при недоступной шине", i)
	}
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, publications, countOf(failures, "bus/publish"),
		"каждый неотправленный конверт обязан считаться отказом шины, получено %v", failures)
	log := sink.String()
	assert.Equalf(t, 1, strings.Count(log, "публикация на шину не удалась"),
		"%d отказов шины подряд обязаны дать одну запись, журнал: %s", publications, log)
}

// Полная очередь шины отбрасывает конверт за конвертом: журнал получает одну
// запись на окно, метрика — каждый отброшенный.
func TestFullBusQueueDropsAreLoggedOnceButEachIsCounted(t *testing.T) {
	bus := newStuckBus(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Bus: bus, Metrics: spy, Logger: sink.logger(), BusQueueMessages: 1})

	const publications = 10
	for i := range publications {
		_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
		require.NoErrorf(t, err, "публикация %d исполняется и при полной очереди шины", i)
		if i == 0 {
			<-bus.entered
		}
	}

	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, publications-1, countOf(failures, "bus/publish"),
		"предел один, и он занят висящим конвертом: остальные отброшены и посчитаны, получено %v", failures)
	assert.Equalf(t, 1, strings.Count(sink.String(), "очередь шины полна"),
		"%d отброшенных конвертов обязаны дать одну запись, журнал: %s", publications-1, sink.String())
}

// socketTimeoutStore висит до срока операции и отвечает тем, чем отвечает
// go-redis с ContextTimeoutEnabled: сетевым таймаутом сокета, а не ошибкой
// контекста, — драйвер помечает его неизвестным исходом.
type socketTimeoutStore struct{ *pickyStore }

func (s *socketTimeoutStore) Commit(ctx context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	if len(drafts) == 1 && drafts[0].Message.GetBody() == "!сокет" {
		s.mu.Lock()
		s.calls = append(s.calls, 1)
		s.mu.Unlock()
		<-ctx.Done()
		timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
		return nil, fmt.Errorf("%w: запись партии арендатора %q: %w", ErrUncertain, tn, timeout)
	}
	return s.pickyStore.Commit(ctx, tn, drafts)
}

// Повтор, оборванный исчерпанным бюджетом, журнал называет бюджетом, чем бы ни
// ответил драйвер: go-redis отдаёт на сроке сетевой таймаут сокета, а не
// context.DeadlineExceeded, и до шага 23 журнал говорил «хранилище не
// отвечает» там, где повтор остановил бюджет.
func TestRetryCutByBudgetIsNamedBudgetOnSocketTimeout(t *testing.T) {
	const opTimeout = 200 * time.Millisecond
	store := &socketTimeoutStore{pickyStore: &pickyStore{fakeStore: newFakeStore(), slow: 150 * time.Millisecond}}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, StoreTimeout: opTimeout, Metrics: spy, Logger: sink.logger()})

	_, err := core.Publish(t.Context(), publishBodies(t, "!долго", "!сокет", "после"))

	require.Errorf(t, err, "ожидающий узнаёт об отказе")
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, []string{PublishError, PublishUnknown, PublishError}, published,
		"медленный отказ — error, оборванный сроком — unknown, остаток — error")
	assert.Containsf(t, sink.String(), "бюджет",
		"повтор, оборванный исчерпанным бюджетом, журнал называет бюджетом и на таймауте сокета, журнал: %s", sink.String())
	assert.NotContainsf(t, sink.String(), "хранилище не отвечает",
		"причина остановки — бюджет, а не отказ хранилища посреди срока, журнал: %s", sink.String())
}
