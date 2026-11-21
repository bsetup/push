package push

import (
	"context"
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

// Журнал отказов ядра прореживается (logrepeat), метрики считают каждое
// событие. Текст ошибки не повторяет одно и то же дважды.

// failingStore отказывает каждой фиксации так же, как отказывают драйверы:
// их текст сам называет операцию и арендатора.
type failingStore struct{ *fakeStore }

func (s *failingStore) Commit(_ context.Context, tn string, _ []Draft) ([]protocol.MessageID, error) {
	return nil, fmt.Errorf("запись партии арендатора %q: диск полон", tn)
}

// Хранилище, отказывающее каждой публикации, оставляет в журнале одну запись
// на окно, а метрика считает каждую потерянную публикацию (NFR-13). Текст
// ошибки в записи не повторяет арендатора: его называет драйвер, а атрибутом
// он уже назван.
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

// Лежащая шина отказывает каждой попытке: журнал получает одну запись на окно,
// отказ драйвера считается один раз на пачку, а каждая следующая попытка —
// счётчиком повторов. Конверты при этом не теряются: поднятая шина получает
// все.
func TestBusOutageIsLoggedOnceButEachRetryIsCounted(t *testing.T) {
	bus := newOutageBus()
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: quickRetry, BusRetryMaxDelay: quickRetry,
	})

	const publications, attempts = 10, 10
	publishN(t, core, publications)
	bus.awaitAttempts(t, attempts, "отказавшая пачка обязана повторяться, пока шина лежит")
	bus.down.Store(false)
	require.NoErrorf(t, core.Drain(t.Context()), "поднятая шина обязана принять очередь")

	assert.Lenf(t, bus.envelopes(), publications, "поднятая шина получает все конверты, отказ их не терял")
	retries, _ := spy.courierEvents()
	assert.GreaterOrEqualf(t, retries, attempts-1, "каждая попытка сверх первой обязана считаться повтором")
	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, 1, countOf(failures, "bus/publish"),
		"пачка, повторённая до успеха, — один отказ драйвера, получено %v", failures)
	log := sink.String()
	assert.Equalf(t, 1, strings.Count(log, "публикация на шину не удалась"),
		"%d отказов шины подряд обязаны дать одну запись, журнал: %s", retries+1, log)
}

// Полная очередь шины отбрасывает конверт за конвертом: журнал получает одну
// запись на окно, счётчик неотправленных — каждый отброшенный.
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

	_, unsent := spy.courierEvents()
	assert.Equalf(t, publications-1, unsent[BusUnsentOverflow],
		"предел один, и он занят висящим конвертом: остальные отброшены и посчитаны, получено %v", unsent)
	assert.Equalf(t, 1, strings.Count(sink.String(), "очередь шины полна"),
		"%d отброшенных конвертов обязаны дать одну запись, журнал: %s", publications-1, sink.String())
}

// socketTimeoutStore висит до срока операции и отвечает, как go-redis с
// ContextTimeoutEnabled: сетевым таймаутом сокета вместо ошибки контекста.
// Драйвер помечает такой отказ неизвестным исходом (ErrUncertain).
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
// context.DeadlineExceeded, и запись не говорит «хранилище не отвечает», когда
// повтор остановил бюджет.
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
