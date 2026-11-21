package push

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/tenant"
)

// Остановка при лежащей или висящей шине (courier_retry.go, ADR-0080, п. 7):
// когда срок вышел, Drain сам сбрасывает пачку в отправке или в повторе и
// очередь за ней и пишет об этом до возврата — следом процесс закрывает
// драйверы и выходит, и запись, отложенная до конца попытки, не появилась бы
// вовсе.

// drainWithin вызывает Drain со сроком short и ждёт его не дольше двух секунд:
// остановку, которую держит шина, тест видит отказом, а не зависанием.
func drainWithin(t *testing.T, core *Core, short time.Duration) error {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), short)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- core.Drain(ctx) }()
	return outcome(t, done, 2*time.Second, "Drain держит остановку дольше её срока")
}

// lastDepth — последнее значение глубины очереди шины арендатора стенда.
func lastDepth(t *testing.T, spy *metricsSpy) int {
	t.Helper()
	depth := spy.busQueueDepths(testTenant(t).ID)
	require.NotEmptyf(t, depth, "глубина очереди шины обязана сообщаться")
	return depth[len(depth)-1]
}

// Отправитель, ждущий повтора, остановку дольше её срока не держит. Drain,
// когда срок вышел, сбрасывает пачку в повторе и очередь за ней, считает их и
// пишет запись error до возврата; пауза повтора прерывается, и отправитель
// второй раз их не считает. Конверт, пришедший после срока, отказавший с
// первой попытки, сбрасывается сразу, и его запись несёт отказ драйвера.
// Номера сброшенных израсходованы, но хвост уходящего процесса соседи не
// увидят: следующего конверта не будет (ADR-0080, остаточные случаи).
func TestDrainGivesUpOnRetryingCourier(t *testing.T) {
	bus := newOutageBus()
	spy := &metricsSpy{}
	sink := &logSink{}
	// Пауза в час: отправитель, освободившийся за секунды, докажет, что
	// срок остановки прерывает паузу повтора, а не дожидается её.
	core := newCore(t, Options{
		Bus: bus, Metrics: spy, Logger: sink.logger(), BusRetryDelay: time.Hour, BusRetryMaxDelay: time.Hour,
	})

	publishN(t, core, 1)
	bus.awaitAttempts(t, 1, "первая пачка обязана отказать")
	publishN(t, core, 2)
	drained := drainWithin(t, core, 50*time.Millisecond)

	require.ErrorIsf(t, drained, context.DeadlineExceeded, "лежащая шина держит Drain до срока остановки")
	_, unsent := spy.courierEvents()
	assert.Equalf(t, 3, unsent[BusUnsentShutdown],
		"к возврату Drain пачка в повторе и очередь за ней сброшены и посчитаны")
	log := sink.String()
	assert.Containsf(t, log, "срок остановки вышел", "к возврату Drain сброс оставил запись в журнале: %s", log)
	assert.Containsf(t, log, "envelopes=3", "запись называет число сброшенных конвертов: %s", log)
	assert.Zerof(t, lastDepth(t, spy), "сброшенная очередь шины — ноль")

	publishN(t, core, 1)
	require.NoErrorf(t, outcome(t, func() chan error {
		done := make(chan error, 1)
		go func() { done <- core.Drain(t.Context()) }()
		return done
	}(), 2*time.Second, "отправитель держит очередь после срока остановки"),
		"отправитель, сбросивший очередь, свободен: пауза в час прервана")

	_, unsent = spy.courierEvents()
	assert.Equalf(t, 4, unsent[BusUnsentShutdown],
		"пачка в повторе не посчитана второй раз, а конверт после срока сброшен с первой попытки")
	assert.Containsf(t, sink.String(), `error="шина лежит"`,
		"запись о сбросе конверта после срока несёт отказ драйвера: %s", sink.String())
	assert.Equalf(t, 2, strings.Count(sink.String(), "срок остановки вышел"),
		"две записи о сбросе: у Drain и у конверта после срока, журнал: %s", sink.String())
	assert.Emptyf(t, bus.envelopes(), "лежащая шина не получила ничего")
	assert.Zerof(t, lastDepth(t, spy), "опустевшая очередь шины — ноль")
	_, _, _, failures := spy.snapshot()
	assert.Equalf(t, 1, countOf(failures, "bus/publish"),
		"отказ драйвера — только до срока: попытку после срока отменила остановка, получено %v", failures)
}

// deafBus — шина, публикация которой висит, пока тест её не отпустит, и
// отмены контекста не слышит: так go-redis дочитывает сокет до срока чтения,
// а отмену видит только между командами.
type deafBus struct{ *stuckBus }

func (b *deafBus) Publish(ctx context.Context, envs ...Envelope) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return b.fakeBus.Publish(ctx, envs...)
}

// Висящая шина остановку тоже не держит: попытку, идущую в момент срока, Drain
// отменяет и, не дожидаясь её конца, считает её пачку и очередь за ней
// сброшенными — запись и счётчик ложатся до возврата Drain. Драйвер, отмену
// слышащий, отпускает отправителя сразу. Драйвер, не слышащий, отпускает его
// позже, и пачку, ушедшую всё же на шину, отправитель второй раз не считает:
// очередь — ноль, а не меньше.
func TestDrainCountsHangingBatchBeforeReturning(t *testing.T) {
	cases := []struct {
		name    string
		bus     func(*stuckBus) Bus
		timeout time.Duration
		sent    int
	}{
		{"попытка слышит отмену", func(b *stuckBus) Bus { return b }, 0, 0},
		// Так в бою: bus.op_timeout больше нуля, и у попытки свой срок.
		{"попытка со сроком слышит отмену", func(b *stuckBus) Bus { return b }, time.Hour, 0},
		{"попытка отмены не слышит", func(b *stuckBus) Bus { return &deafBus{stuckBus: b} }, 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stuck := newStuckBus(t)
			spy := &metricsSpy{}
			sink := &logSink{}
			core := newCore(t, Options{Bus: c.bus(stuck), BusTimeout: c.timeout, Metrics: spy, Logger: sink.logger()})

			publishN(t, core, 1)
			<-stuck.entered
			publishN(t, core, 2)
			drained := drainWithin(t, core, 50*time.Millisecond)

			require.ErrorIsf(t, drained, context.DeadlineExceeded, "висящая шина держит Drain до срока остановки")
			_, unsent := spy.courierEvents()
			assert.Equalf(t, 3, unsent[BusUnsentShutdown],
				"к возврату Drain пачка в отправке и очередь за ней сброшены и посчитаны")
			assert.Containsf(t, sink.String(), "envelopes=3",
				"к возврату Drain сброс оставил запись с числом конвертов: %s", sink.String())

			stuck.open()
			require.NoErrorf(t, outcome(t, func() chan error {
				done := make(chan error, 1)
				go func() { done <- core.Drain(t.Context()) }()
				return done
			}(), 2*time.Second, "отправитель держит очередь после срока остановки"), "отправитель обязан освободиться")
			_, unsent = spy.courierEvents()
			assert.Equalf(t, 3, unsent[BusUnsentShutdown], "сброшенное не считается второй раз")
			assert.Lenf(t, stuck.envelopes(), c.sent,
				"на шину уходит лишь пачка попытки, которая отмены не слышит и успела после срока")
			assert.Zerof(t, lastDepth(t, spy), "сброшенная очередь шины — ноль, а не меньше")
			_, _, _, failures := spy.snapshot()
			assert.Zerof(t, countOf(failures, "bus/publish"),
				"попытку отменила остановка, драйвер не отказывал, получено %v", failures)
		})
	}
}

// lateBus — шина, публикация которой висит, не слыша отмены, а отпущенная —
// падает с паникой или отвергает пачку как неотправляемую.
type lateBus struct {
	*stuckBus
	refuse bool
}

func (b *lateBus) Publish(context.Context, ...Envelope) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	if b.refuse {
		return fmt.Errorf("%w: поздний отказ", ErrUnsendable)
	}
	panic("поздняя паника драйвера")
}

// Пачку, которую остановка уже сбросила и посчитала, поздний исход попытки
// второй раз не считает — ни паника драйвера, ни отказ ErrUnsendable: один
// конверт — один счёт по всем причинам. Но и не молчит: паника — дефект, и
// запись о ней несёт значение и стек, а запись об отказе — его текст; обе
// называют пачку уже посчитанной на остановке.
func TestLateDriverFailureAfterDeadlineIsCountedOnce(t *testing.T) {
	for _, c := range []struct {
		name   string
		refuse bool
		record []string
	}{
		{"паника", false, []string{"упала с паникой после срока остановки", "поздняя паника драйвера", "stack="}},
		{"неотправляемая пачка", true, []string{"отвергнута драйвером после срока остановки", "поздний отказ"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stuck := newStuckBus(t)
			spy := &metricsSpy{}
			sink := &logSink{}
			core := newCore(t, Options{Bus: &lateBus{stuckBus: stuck, refuse: c.refuse}, Metrics: spy, Logger: sink.logger()})

			publishN(t, core, 1)
			<-stuck.entered
			require.ErrorIsf(t, drainWithin(t, core, 50*time.Millisecond), context.DeadlineExceeded,
				"висящая шина держит Drain до срока остановки")
			stuck.open()
			require.NoErrorf(t, outcome(t, func() chan error {
				done := make(chan error, 1)
				go func() { done <- core.Drain(t.Context()) }()
				return done
			}(), 2*time.Second, "отправитель держит очередь после срока остановки"), "отправитель обязан освободиться")

			_, unsent := spy.courierEvents()
			assert.Equalf(t, map[string]int{BusUnsentShutdown: 1}, unsent,
				"конверт, сброшенный остановкой, поздний исход попытки второй раз не считает")
			for _, part := range c.record {
				assert.Containsf(t, sink.String(), part, "поздний исход попытки не молчит: запись несёт %q: %s",
					part, sink.String())
			}
			assert.Containsf(t, sink.String(), "уже посчитана сброшенной",
				"запись называет пачку уже посчитанной на остановке: %s", sink.String())
		})
	}
}

// Сброс на остановке считает каждого арендатора, и с одним конвертом тоже, и
// пишет одну запись на всех: число конвертов, число арендаторов и их имена.
func TestDrainCountsEachTenantInOneRecord(t *testing.T) {
	stuck := newStuckBus(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Bus: stuck, Metrics: spy, Logger: sink.logger()})
	a, b := twoTenants(t)
	for _, tn := range []*tenant.Tenant{b, a} {
		req := publishBatch(t, 1, 1)
		req.Tenant = tn
		_, err := core.Publish(t.Context(), req)
		require.NoErrorf(t, err, "публикация арендатора %s обязана исполниться", tn.ID)
	}

	require.ErrorIsf(t, drainWithin(t, core, 50*time.Millisecond), context.DeadlineExceeded,
		"висящая шина держит Drain до срока остановки")

	_, unsent := spy.courierEvents()
	assert.Equalf(t, 2, unsent[BusUnsentShutdown], "по конверту каждого арендатора сброшено и посчитано")
	log := sink.String()
	assert.Equalf(t, 1, strings.Count(log, "срок остановки вышел"), "одна запись на всех арендаторов: %s", log)
	for _, attr := range []string{"envelopes=2", "tenants=2", "tenant=portal-a,portal-b"} {
		assert.Containsf(t, log, attr, "запись о сбросе называет %s: %s", attr, log)
	}
}
