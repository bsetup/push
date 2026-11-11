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

// peerOther — uid другого инстанса в реестре процессов.
const peerOther = "host-b-11111-0badc0de"

// resyncStand — ядро с приёмом с шины, одной локальной подпиской и реестром
// процессов. Поток шины без буфера: отправка следующего конверта завершается,
// только когда ядро разобрало предыдущий, — так тест знает, что отметка
// разрыва уже учтена.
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

// registry кладёт в реестр процессов живые записи uids — и только их.
func (s *resyncStand) registry(uids ...string) {
	s.presence.mu.Lock()
	defer s.presence.mu.Unlock()
	s.presence.procs = nil
	for _, uid := range uids {
		s.presence.procs = append(s.presence.procs, ProcessStats{UID: uid, At: time.Now()})
	}
}

// failPresence ломает реестр присутствия: каждое его чтение отказывает.
func (s *resyncStand) failPresence(err error) {
	s.presence.mu.Lock()
	defer s.presence.mu.Unlock()
	s.presence.err = err
}

// observe — то, что процесс делает после каждой публикации своей записи:
// читает реестр и запоминает, были ли в нём другие инстансы.
func (s *resyncStand) observe(t *testing.T) {
	t.Helper()
	s.core.RefreshPeers(t.Context())
}

// breakBus ставит в поток отметку разрыва и дожидается, пока ядро её учтёт:
// следующий конверт — собственный, ядро его пропускает, — принимается только
// после разбора отметки.
func (s *resyncStand) breakBus(t *testing.T) {
	t.Helper()
	s.bus.stream <- Envelope{Broken: true}
	s.bus.stream <- Envelope{Origin: testOrigin}
}

// resync ставит в поток шины отметку восстановления, ждёт записи о ней и
// отдаёт журнал с этой записи.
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

// requireDropped ждёт снятия соединения причиной восстановления шины.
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

// Другой инстанс в реестре сейчас — его конверты, опубликованные за разрыв,
// сюда не пришли и уже не придут: докачать их клиент может, только
// переподключившись (П4-07, ADR-0044).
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

// Другой инстанс был в реестре при последнем чтении до разрыва, а сейчас в
// реестре только этот процесс: запись соседа могла истечь за время сбоя
// (живёт online_ttl + online_delta), а своя — уже обновиться. Значит, сосед
// мог публиковать, и соединения снимаются. Чтение реестра в разрыве знания «до
// разрыва» не меняет. На коде круга исправлений 1 ядро здесь решало «я один»,
// и клиенты молча теряли конверты соседа.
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

// Реестр без собственной записи процесса ненадёжен: так выглядит Redis,
// перезапущенный без данных, — пустой реестр отвечает без ошибки, и «других
// нет» в нём ничего не доказывает. Соединения снимаются.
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

// Без знания о реестре до разрыва — процесс его не прочитал или прочитал без
// своей записи — одиночество не доказано, и соединения снимаются.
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

// Один инстанс — доказанно: свой в реестре был и до разрыва, и есть сейчас,
// других не было и нет. Чужих конвертов за разрыв не было, и закрывать
// соединения значило бы гнать всех клиентов на переподключение и докачку на
// ровном месте. Так выглядит режим single — шина redis при одном процессе —
// при обычном сетевом сбое.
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

// Реестр не прочитан — признаков одиночества нет, и соединения снимаются:
// лишняя докачка дешевле молча потерянных конвертов. Отказ чтения считается
// метрикой драйвера присутствия.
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

// Отказ чтения реестра после публикации своей записи виден: запись warn
// (прореживается) и счётчик отказов драйвера присутствия. Знание о других
// инстансах при этом остаётся прежним — отказ не доказывает одиночества.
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

// Восстановление размораживает знание: после первого разрыва процесс снова
// учится у реестра. Два цикла: одиночка — разрыв — соединения оставлены;
// появился сосед — перечитывание — разрыв — в реестре только свой (запись
// соседа истекла за сбой) — соединения сняты. Без размораживания второе
// перечитывание пропадало бы, и второй разрыв молча решил бы «я один».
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

// holdNextRead останавливает следующее чтение реестра процессов до чтения и
// отдаёт канал, сообщающий о входе в него, и функцию, отпускающую его.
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

// Перечитывание реестра, застигнутое разрывом, знания не меняет: что оно
// прочитало — реестр до разрыва или уже стёртый тем же сбоем, — неизвестно.
// Знание меняет только чтение, не пересёкшее ни разрыва, ни восстановления
// (поколение знания при нём не менялось). Два случая: чтение началось до
// разрыва и закончилось после восстановления, и чтение началось в разрыве. В
// обоих реестр читается уже стёртым — только своя запись, — и, будь такое
// чтение принято, следующий разрыв решил бы «я один», хотя сосед был. На коде
// круга исправлений 2 заморозка проверялась в момент записи, и оба чтения
// принимались.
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

// Перечитывание сразу после удачной публикации своей записи, не нашедшее её,
// знания не меняет — и не молчит: реестр, вероятно, стёрт, и это запись warn
// (прореживается).
func TestRefreshWithoutOwnRecordIsLogged(t *testing.T) {
	s := newResyncStand(t)
	s.registry(peerOther)

	s.observe(t)

	log := s.sink.String()
	assert.Containsf(t, log, "реестр процессов прочитан без записи этого процесса",
		"перечитывание без своей записи обязано оставить запись: %s", log)
	assert.Containsf(t, log, "level=WARN", "запись — warn: %s", log)
}
