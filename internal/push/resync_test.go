package push

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
)

// resyncStand — ядро с приёмом с шины, одной локальной подпиской и реестром
// процессов, в котором уже лежат записи procs.
type resyncStand struct {
	bus      *fakeBus
	presence *fakePresence
	sink     *logSink
	metrics  *metricsSpy
	sub      *Subscription
}

func newResyncStand(t *testing.T, procs ...string) *resyncStand {
	t.Helper()
	s := &resyncStand{bus: newFakeBus(), presence: newFakePresence(), sink: &logSink{}, metrics: &metricsSpy{}}
	for _, uid := range procs {
		s.presence.procs = append(s.presence.procs, ProcessStats{UID: uid, At: time.Now()})
	}
	core := newCore(t, Options{Bus: s.bus, Presence: s.presence, Logger: s.sink.logger(), Metrics: s.metrics})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = core.Consume(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var err error
	s.sub, err = core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}})
	require.NoErrorf(t, err, "подписка обязана пройти")
	return s
}

// failPresence ломает реестр присутствия: каждое его чтение отказывает.
func (s *resyncStand) failPresence(err error) {
	s.presence.mu.Lock()
	defer s.presence.mu.Unlock()
	s.presence.err = err
}

// resync ставит в поток шины отметку восстановления и ждёт записи о ней.
func (s *resyncStand) resync(t *testing.T) string {
	t.Helper()
	s.bus.stream <- Envelope{Resync: true}
	if !assert.Eventually(t, func() bool {
		return strings.Contains(s.sink.String(), "подписка на шину восстановлена")
	},
		2*time.Second, time.Millisecond) {
		t.Fatalf("восстановление подписки на шину обязано оставить запись, журнал: %s", s.sink.String())
	}
	return s.sink.String()
}

// Отметка восстановления в потоке шины снимает локальные соединения, когда в
// реестре процессов есть другой инстанс: его конверты, опубликованные за
// разрыв, сюда не пришли и уже не придут — докачать их клиент может, только
// переподключившись (П4-07, ADR-0044).
func TestResyncWithAnotherInstanceDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t, testOrigin, "host-b-11111-0badc0de")

	log := s.resync(t)

	select {
	case <-s.sub.Conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("при другом инстансе в реестре отметка восстановления обязана снять соединение, журнал: %s", log)
	}
	assert.Equalf(t, hub.ReasonResync, s.sub.Conn.Reason(), "причина — восстановление шины")
	assert.Containsf(t, log, "level=WARN", "снятие соединений — запись warn: %s", log)
}

// Один инстанс — пропускать нечего: чужих конвертов за разрыв не было, и
// закрывать соединения значило бы гнать всех клиентов на переподключение и
// докачку на ровном месте. Так выглядит режим single — шина redis при одном
// процессе. На коде шага 23 до круга исправлений 1 каждый сбой Redis в single
// давал 1012 всем WebSocket и 304 всем опросам.
func TestResyncOfSingleInstanceKeepsConnections(t *testing.T) {
	s := newResyncStand(t, testOrigin)

	log := s.resync(t)

	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"без других инстансов в реестре соединения не снимаются, журнал: %s", log)
	assert.Containsf(t, log, "level=INFO", "восстановление без снятия — запись info: %s", log)
	assert.Containsf(t, log, "соединения не закрываются", "запись называет, что соединения оставлены: %s", log)
}

// Реестр процессов не прочитан — признаков одиночества нет, и соединения
// снимаются: лишняя докачка дешевле молча потерянных конвертов. Отказ чтения
// считается метрикой драйвера присутствия.
func TestResyncWithUnreadableRegistryDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t, testOrigin)
	s.failPresence(errors.New("присутствие недоступно"))

	log := s.resync(t)

	select {
	case <-s.sub.Conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("при непрочитанном реестре процессов соединения обязаны сниматься, журнал: %s", log)
	}
	assert.Equalf(t, hub.ReasonResync, s.sub.Conn.Reason(), "причина — восстановление шины")
	assert.Containsf(t, log, "присутствие недоступно", "запись называет причину, по которой реестр не прочитан: %s", log)
	_, _, _, failures := s.metrics.snapshot()
	assert.Containsf(t, failures, DriverPresence+"/processes", "отказ чтения реестра обязан считаться: %v", failures)
}
