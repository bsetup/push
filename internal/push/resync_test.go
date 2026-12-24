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

const peerOther = "host-b-11111-0badc0de"

// Небуферизованный поток позволяет синхронизировать обработку отметок.
type resyncStand struct {
	core     *Core
	bus      *fakeBus
	presence *fakePresence
	sink     *logSink
	metrics  *metricsSpy
	sub      *Subscription
}

func newResyncStand(t *testing.T) *resyncStand {
	t.Helper()
	s := &resyncStand{bus: newFakeBus(), presence: newFakePresence(), sink: &logSink{}, metrics: &metricsSpy{}}
	s.bus.stream = make(chan Envelope)
	s.core = newCore(t, Options{Bus: s.bus, Presence: s.presence, Logger: s.sink.logger(), Metrics: s.metrics})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.core.Consume(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var err error
	s.sub, err = s.core.Subscribe(
		t.Context(),
		SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}},
	)
	require.NoErrorf(t, err, "подписка обязана пройти")
	return s
}

func (s *resyncStand) registry(uids ...string) {
	s.presence.mu.Lock()
	defer s.presence.mu.Unlock()
	s.presence.procs = nil
	for _, uid := range uids {
		s.presence.procs = append(s.presence.procs, ProcessStats{UID: uid, At: time.Now()})
	}
}

func (s *resyncStand) failPresence(err error) {
	s.presence.mu.Lock()
	defer s.presence.mu.Unlock()
	s.presence.err = err
}

func (s *resyncStand) observe(t *testing.T) {
	t.Helper()
	s.core.RefreshPeers(t.Context())
}

func (s *resyncStand) breakBus(t *testing.T) {
	t.Helper()
	s.bus.stream <- Envelope{Broken: true}
	s.bus.stream <- Envelope{Origin: testOrigin}
}

func (s *resyncStand) resync(t *testing.T) string {
	t.Helper()
	const record = "подписка на шину восстановлена"
	before := len(s.sink.String())
	s.bus.stream <- Envelope{Resync: true}
	if !assert.Eventually(t, func() bool { return strings.Contains(s.sink.String()[before:], record) },
		2*time.Second, time.Millisecond) {
		t.Fatalf("восстановление подписки на шину обязано оставить запись, журнал: %s", s.sink.String())
	}
	return s.sink.String()[before:]
}

func (s *resyncStand) requireDropped(t *testing.T, log string) {
	t.Helper()
	select {
	case <-s.sub.Conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("отметка восстановления обязана снять соединение, журнал: %s", log)
	}
	assert.Equalf(t, hub.ReasonResync, s.sub.Conn.Reason(), "причина — восстановление шины")
	assert.Containsf(t, log, "level=WARN", "снятие соединений — запись warn: %s", log)
}

func TestResyncWithAnotherInstanceDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)
	s.registry(testOrigin, peerOther)

	log := s.resync(t)

	s.requireDropped(t, log)
	assert.Containsf(t, log, "instances=1", "запись называет число других инстансов: %s", log)
}

func TestResyncAfterPeerSeenBeforeBreakDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin, peerOther)
	s.observe(t)
	s.breakBus(t)
	s.registry(testOrigin)
	s.observe(t)

	log := s.resync(t)

	s.requireDropped(t, log)
	assert.Containsf(t, log, "до разрыва", "запись называет причину — сосед был до разрыва: %s", log)
}

func TestResyncWithRegistryLackingOwnRecordDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)
	s.registry()

	log := s.resync(t)

	s.requireDropped(t, log)
	assert.Containsf(t, log, "нет записи этого процесса", "запись называет причину — реестр без своей записи: %s", log)
}

func TestResyncWithoutKnowledgeBeforeBreakDropsLocalConnections(t *testing.T) {
	for name, before := range map[string][]string{
		"реестр до разрыва не читался":           nil,
		"реестр до разрыва был без своей записи": {},
	} {
		t.Run(name, func(t *testing.T) {
			s := newResyncStand(t)
			if before != nil {
				s.registry(before...)
				s.observe(t)
			}
			s.breakBus(t)
			s.registry(testOrigin)

			log := s.resync(t)

			s.requireDropped(t, log)
			assert.Containsf(t, log, "до разрыва", "запись называет причину — знания до разрыва нет: %s", log)
		})
	}
}

func TestResyncOfSingleInstanceKeepsConnections(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)

	log := s.resync(t)

	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"без других инстансов до разрыва и сейчас соединения не снимаются, журнал: %s", log)
	assert.Containsf(t, log, "level=INFO", "восстановление без снятия — запись info: %s", log)
	assert.Containsf(t, log, "соединения не закрываются", "запись называет, что соединения оставлены: %s", log)
}

func TestResyncWithUnreadableRegistryDropsLocalConnections(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)
	s.failPresence(errors.New("присутствие недоступно"))

	log := s.resync(t)

	s.requireDropped(t, log)
	assert.Containsf(t, log, "присутствие недоступно", "запись называет причину, по которой реестр не прочитан: %s", log)
	_, _, _, failures := s.metrics.snapshot()
	assert.Containsf(t, failures, DriverPresence+"/processes", "отказ чтения реестра обязан считаться: %v", failures)
}

func TestRefreshPeersFailureIsLoggedAndCounted(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin, peerOther)
	s.observe(t)
	s.failPresence(errors.New("присутствие недоступно"))
	s.observe(t)

	log := s.sink.String()
	assert.Containsf(t, log, "реестр процессов не прочитан: знание о других инстансах не обновлено",
		"отказ чтения реестра обязан оставить запись: %s", log)
	_, _, _, failures := s.metrics.snapshot()
	assert.Containsf(t, failures, DriverPresence+"/processes", "отказ чтения реестра обязан считаться: %v", failures)

	s.failPresence(nil)
	s.breakBus(t)
	s.registry(testOrigin)
	s.requireDropped(t, s.resync(t))
}

func TestResyncThawsKnowledgeForNextBreak(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)

	first := s.resync(t)
	require.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(), "первый разрыв одиночки соединений не снимает: %s", first)
	require.Containsf(t, first, "соединения не закрываются", "первый разрыв — запись info: %s", first)

	s.registry(testOrigin, peerOther)
	s.observe(t)
	s.breakBus(t)
	s.registry(testOrigin)

	second := s.resync(t)
	s.requireDropped(t, second)
	assert.Containsf(t, second, "до разрыва", "второй разрыв снимает соединения — сосед был до него: %s", second)
}

func (s *resyncStand) holdNextRead() (entered <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	var once bool
	s.presence.mu.Lock()
	s.presence.hold = func() {
		if once {
			return
		}
		once = true
		close(in)
		<-out
	}
	s.presence.mu.Unlock()
	return in, func() { close(out) }
}

func TestRefreshSpanningBreakDoesNotChangeKnowledge(t *testing.T) {
	for name, startDuringBreak := range map[string]bool{
		"чтение началось до разрыва": false,
		"чтение началось в разрыве":  true,
	} {
		t.Run(name, func(t *testing.T) {
			s := newResyncStand(t)
			s.registry(testOrigin, peerOther)
			s.observe(t)

			entered, release := s.holdNextRead()
			refreshed := make(chan struct{})
			refresh := func() {
				go func() {
					defer close(refreshed)
					s.core.RefreshPeers(context.Background())
				}()
				<-entered
			}
			if !startDuringBreak {
				refresh()
			}
			s.breakBus(t)
			s.registry(testOrigin)
			if startDuringBreak {
				refresh()
			}
			s.requireDropped(t, s.resync(t))
			release()
			<-refreshed

			sub, err := s.core.Subscribe(
				t.Context(),
				SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanOther)}},
			)
			require.NoErrorf(t, err, "новая подписка обязана пройти")
			s.sub = sub
			s.breakBus(t)
			second := s.resync(t)
			s.requireDropped(t, second)
			assert.Containsf(t, second, "до разрыва",
				"знание о соседе пережило чтение, застигнутое разрывом: второй разрыв снимает соединения: %s", second)
		})
	}
}

func TestRefreshWithoutOwnRecordIsLogged(t *testing.T) {
	s := newResyncStand(t)
	s.registry(peerOther)

	s.observe(t)

	log := s.sink.String()
	assert.Containsf(t, log, "реестр процессов прочитан без записи этого процесса",
		"перечитывание без своей записи обязано оставить запись: %s", log)
	assert.Containsf(t, log, "level=WARN", "запись — warn: %s", log)
}
