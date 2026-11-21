package push

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
)

// Номера конвертов шины (sequence.go, ADR-0080): издатель нумерует конверты
// арендатора, приёмник отбрасывает повторы и на разрыве номеров снимает
// соединения арендатора.

// seqEnvelope — конверт издателя origin с номером seq и сообщением номер n в
// приватный канал подписки стенда.
func seqEnvelope(t *testing.T, origin string, seq, n uint64, body string) Envelope {
	t.Helper()
	env := envelope(t, origin, n, body)
	env.Seq = seq
	return env
}

// feed ставит конверты в поток шины, дожидается, пока ядро разберёт последний,
// и отдаёт журнал с первого: следующий конверт (собственный, ядро его
// пропускает) принимается только после разбора предыдущего.
func (s *resyncStand) feed(t *testing.T, envs ...Envelope) string {
	t.Helper()
	before := len(s.sink.String())
	for _, env := range envs {
		s.bus.stream <- env
	}
	s.bus.stream <- Envelope{Origin: testOrigin}
	return s.sink.String()[before:]
}

// Повтор конверта — номер не больше последнего у пары (издатель, арендатор) —
// отбрасывается: шина, повторившая конверт, иначе дважды разослала бы его тем
// же соединениям. Повтор — не потеря: соединение остаётся, а событие считает
// счётчик.
func TestDuplicateEnvelopeIsDeliveredOnce(t *testing.T) {
	s := newResyncStand(t)
	first := seqEnvelope(t, peerOther, 1, 1, `"m1"`)

	log := s.feed(t, first, first, seqEnvelope(t, peerOther, 2, 2, `"m2"`))

	assert.Equalf(t, `"m1"`, receive(t, s.sub.Conn).GetBody(), "первый конверт пары доходит, журнал: %s", log)
	assert.Equalf(t, `"m2"`, receive(t, s.sub.Conn).GetBody(), "повтор m1 отброшен: следом за m1 приходит m2")
	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(), "повтор — не потеря: соединение остаётся")
	dups, gaps := s.metrics.sequenceEvents()
	assert.Equalf(t, 1, dups, "повтор считается счётчиком")
	assert.Zerof(t, gaps, "повтор — не разрыв номеров")
}

// Разрыв номеров пары — конверты между последним и пришедшим потеряны у
// издателя (очередь шины полна, паника публикации) — снимает соединения этого
// арендатора причиной восстановления шины: клиенты переподключатся и докачают
// пропущенное по курсору. Сам конверт разрыва не рассылается. Номер разрыва
// принимается: следующий конверт пары доходит до соединения, вставшего после
// снятия, и разрывом уже не считается. Соединения другого арендатора — на тех
// же каналах и от того же издателя — остаются: номера у арендаторов свои.
// Первый конверт пары — точка отсчёта, с какого бы номера он ни начался:
// процесс встречает издателя посреди его потока.
func TestSequenceGapDropsOnlyThatTenant(t *testing.T) {
	s := newResyncStand(t)
	const neighbour = "portal-b"
	other := s.core.Hub().Add(neighbour, []channel.Ref{ref(t, chanPrivate)}, 0)
	ofNeighbour := func(seq, n uint64, body string) Envelope {
		env := seqEnvelope(t, peerOther, seq, n, body)
		env.Tenant = neighbour
		return env
	}

	s.feed(t, seqEnvelope(t, peerOther, 1, 1, `"a1"`), ofNeighbour(7, 2, `"b7"`))
	require.Equalf(t, `"a1"`, receive(t, s.sub.Conn).GetBody(), "первый конверт пары доходит")
	require.Equalf(t, `"b7"`, receive(t, other).GetBody(),
		"первый конверт пары с номером 7 — точка отсчёта, а не разрыв")

	_, before, _, _ := s.metrics.snapshot()
	log := s.feed(t, seqEnvelope(t, peerOther, 3, 3, `"a3"`))

	s.requireDropped(t, log)
	for _, attr := range []string{
		"origin=" + peerOther, "tenant=" + testTenant(t).ID, "expected=2", "got=3", "connections=1",
	} {
		assert.Containsf(t, log, attr, "запись о разрыве номеров называет %s: %s", attr, log)
	}
	_, after, _, _ := s.metrics.snapshot()
	assert.Equalf(t, before, after, "конверт разрыва не рассылается: доставок арендатора не прибавилось")
	_, gaps := s.metrics.sequenceEvents()
	assert.Equalf(t, 1, gaps, "разрыв номеров считается счётчиком")

	again := s.core.Hub().Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)
	s.feed(t, seqEnvelope(t, peerOther, 4, 4, `"a4"`), ofNeighbour(8, 5, `"b8"`))
	assert.Equalf(t, `"a4"`, receive(t, again).GetBody(),
		"номер разрыва принят: следующий конверт пары доходит до вставшего после снятия")
	assert.Equalf(t, hub.ReasonActive, again.Reason(), "следующий номер после разрыва — не разрыв")
	assert.Equalf(t, `"b8"`, receive(t, other).GetBody(), "соседний арендатор получает следующий конверт пары")
	assert.Equalf(t, hub.ReasonActive, other.Reason(), "соединения соседнего арендатора не снимаются")
	_, gaps = s.metrics.sequenceEvents()
	assert.Equalf(t, 1, gaps, "разрыв по-прежнему один")
}

// Конверт, отброшенный полной очередью шины, расходует свой номер: номер
// выдаётся до проверки переполнения, и приёмник увидит дырку на следующем
// конверте арендатора. Иначе номера шли бы подряд, и потеря у издателя
// осталась бы для остальных инстансов молчаливой.
func TestFullBusQueueLeavesSequenceGap(t *testing.T) {
	bus := newStuckBus(t)
	core := newCore(t, Options{Bus: bus, BusQueueMessages: 3})

	// Первый конверт висит в шине, второй и третий ждут в очереди, четвёртый
	// и пятый не помещаются: предел три, считая висящий.
	queueBehindStuckBus(t, core, bus, 4)
	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "отпущенная шина обязана дослать очередь")
	err := outcome(t, runAsync(context.Background(), core, publishBatch(t, 1, 1)), 2*time.Second,
		"публикация встала за опустевшей шиной")
	require.NoErrorf(t, err, "публикация после переполнения обязана исполниться")
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	var got []uint64
	for _, env := range bus.envelopes() {
		got = append(got, env.Seq)
	}
	assert.Equalf(t, []uint64{1, 2, 3, 6}, got,
		"отброшенные четвёртый и пятый конверты расходуют номера: на шине дырка между 3 и 6")
}

// Паника рассылки зафиксированного сообщения до постановки конверта в очередь
// шины тоже расходует номер: конверт не ушёл остальным инстансам, и приёмник
// обязан увидеть дырку, как при отброшенном очередью (ADR-0080).
func TestPanicDuringDeliveryLeavesSequenceGap(t *testing.T) {
	bus := newFakeBus()
	core := newCore(t, Options{Bus: bus, Metrics: &panicOnDelivered{metricsSpy: &metricsSpy{}}})

	_, err := core.Publish(t.Context(), publishBodies(t, `"первое"`, `"второе"`, `"третье"`))
	require.Errorf(t, err, "ожидающий узнаёт, что исход первого сообщения неизвестен")
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	var got []uint64
	var bodies []string
	for _, env := range bus.envelopes() {
		got = append(got, env.Seq)
		bodies = append(bodies, env.Message.GetBody())
	}
	require.Equalf(t, []string{`"второе"`, `"третье"`}, bodies, "первое упало на рассылке и на шину не ушло")
	assert.Equalf(t, []uint64{2, 3}, got,
		"упавшее на рассылке расходует номер 1: на шине дырка перед вторым")
}

// Отметка Resync сбрасывает учёт номеров: непрерывность потока не доказана, и
// соединения уже сняты — или процесс доказанно один, и снимать нечего.
// Следующий конверт пары — новая точка отсчёта: иначе дырка за разрыв сняла бы
// соединения ещё раз, а у одиночки — впервые и зря. Проверка номеров после
// сброса работает: повтор новой точки отсчёта отбрасывается.
func TestResyncResetsSequences(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin)
	s.observe(t)
	s.feed(t, seqEnvelope(t, peerOther, 1, 1, `"m1"`))
	require.Equalf(t, `"m1"`, receive(t, s.sub.Conn).GetBody(), "конверт до разрыва доходит")
	s.breakBus(t)
	restored := s.resync(t)
	require.Containsf(t, restored, "соединения не закрываются", "процесс доказанно один: %s", restored)

	five := seqEnvelope(t, peerOther, 5, 5, `"m5"`)
	log := s.feed(t, five, five, seqEnvelope(t, peerOther, 6, 6, `"m6"`))

	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"номер 5 после Resync — точка отсчёта, а не разрыв, журнал: %s", log)
	assert.Equalf(t, `"m5"`, receive(t, s.sub.Conn).GetBody(), "конверт новой точки отсчёта доходит")
	assert.Equalf(t, `"m6"`, receive(t, s.sub.Conn).GetBody(), "повтор m5 отброшен: следом приходит m6")
	dups, gaps := s.metrics.sequenceEvents()
	assert.Equalf(t, 1, dups, "повтор новой точки отсчёта считается счётчиком")
	assert.Zerof(t, gaps, "после сброса учёта разрыва номеров нет")
}

// Учёт номеров не копится вечно: пары остановленных и перезапущенных соседей
// (новый запуск — новый uid) иначе росли бы с каждым перезапуском. Пара,
// простоявшая сутки (sequenceIdle), забывается, и её следующий конверт — новая
// точка отсчёта: потеря перед ним не видна, это цена памяти. Пара, писавшая в
// этот срок, помнится, и разрыв у неё виден.
func TestSequencesForgetIdlePairs(t *testing.T) {
	clock := newRateClock()
	s := newSequences(clock.Now)
	check := func(origin string, seq uint64) seqVerdict {
		verdict, _ := s.check(Envelope{Origin: origin, Tenant: "portal-a", Seq: seq})
		return verdict
	}
	const gone = "host-gone-22222-0dead000"

	require.Equalf(t, seqAccept, check(gone, 1), "первый конверт пары — точка отсчёта")
	clock.Advance(sequenceIdle / 2)
	require.Equalf(t, seqAccept, check(peerOther, 1), "первый конверт второй пары — точка отсчёта")
	clock.Advance(sequenceIdle / 2)

	assert.Equalf(t, seqGap, check(peerOther, 3),
		"пара, писавшая в пределах срока простоя, помнится: номер 3 после 1 — разрыв")
	assert.Lenf(t, s.pairs, 1, "пара, простоявшая %s, забыта: её хранение — чистый рост памяти", sequenceIdle)
	assert.Equalf(t, seqAccept, check(gone, 5), "конверт забытой пары — новая точка отсчёта, а не разрыв")
}
