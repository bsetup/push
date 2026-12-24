package push

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
)

// Свой конверт служит барьером обработки отметки.
func (s *resyncStand) resume(t *testing.T, missed ...Envelope) string {
	t.Helper()
	before := len(s.sink.String())
	s.bus.stream <- Envelope{Resumed: true, Missed: missed}
	s.bus.stream <- Envelope{Origin: testOrigin}
	return s.sink.String()[before:]
}

func envelope(t *testing.T, origin string, n uint64, body string) Envelope {
	t.Helper()
	return Envelope{
		Origin:  origin,
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: numbered(t, n, body),
	}
}

func TestResumedThawsPeerKnowledge(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin, peerOther)
	s.observe(t)
	s.breakBus(t)

	first := s.resume(t)
	require.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"восстановление с доказанной непрерывностью соединений не снимает, хотя сосед в реестре: %s", first)

	s.registry(testOrigin)
	s.observe(t)
	s.breakBus(t)

	second := s.resync(t)
	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"перечитанный после Resumed реестр без соседа доказывает одиночество, журнал: %s", second)
	assert.Containsf(t, second, "соединения не закрываются", "второй разрыв — запись info: %s", second)
}

func TestResumedReplayIsDeliveredInMidOrder(t *testing.T) {
	s := newResyncStand(t)
	s.registry(testOrigin, peerOther)
	s.observe(t)
	s.breakBus(t)

	const publisherC = "host-c-22222-0badf00d"
	missed := []Envelope{
		envelope(t, peerOther, 4, `"b4"`),
		envelope(t, publisherC, 2, `"c2"`),
		envelope(t, peerOther, 6, `"b6"`),
		envelope(t, publisherC, 3, `"c3"`),
	}
	log := s.resume(t, missed...)

	var got []string
	for range missed {
		m := nextLive(s.sub, 2*time.Second)
		require.NotNilf(t, m, "каждый конверт пачки обязан дойти; пришло: %v, журнал: %s", got, log)
		got = append(got, m.GetBody())
	}
	assert.Equalf(t, []string{`"c2"`, `"c3"`, `"b4"`, `"b6"`}, got,
		"пачка рассылается по возрастанию mid, а не в порядке потока")
	_, delivered, _, _ := s.metrics.snapshot()
	assert.Equalf(t, []int{1, 1, 1, 1}, delivered, "каждый конверт пачки считается доставкой, как конверт потока")
}

func TestResumedReplaySkipsOwnEnvelopes(t *testing.T) {
	s := newResyncStand(t)
	s.breakBus(t)

	log := s.resume(t, envelope(t, testOrigin, 2, `"эхо"`), envelope(t, peerOther, 3, `"с чужого"`))

	assert.Equalf(t, `"с чужого"`, receive(t, s.sub.Conn).GetBody(),
		"собственный конверт пачки не возвращается подписчику, журнал: %s", log)
	assert.Containsf(t, log, "envelopes=1", "запись считает разосланные конверты, без собственного: %s", log)
}

func TestResumedReplayPutsUnreadableMidLast(t *testing.T) {
	s := newResyncStand(t)
	s.breakBus(t)

	unreadable := envelope(t, peerOther, 1, `"без mid"`)
	unreadable.Message.Id = []byte{0xff}
	missed := []Envelope{unreadable, envelope(t, peerOther, 4, `"m4"`), envelope(t, peerOther, 2, `"m2"`)}
	log := s.resume(t, missed...)

	var got []string
	for range missed {
		m := nextLive(s.sub, 2*time.Second)
		require.NotNilf(t, m, "каждый конверт пачки обязан дойти; пришло: %v, журнал: %s", got, log)
		got = append(got, m.GetBody())
	}
	assert.Equalf(t, []string{`"m2"`, `"m4"`, `"без mid"`}, got,
		"разборчивые mid — по возрастанию, неразборчивый — после них")
}

func TestResumedReplayChecksSequencesInStreamOrder(t *testing.T) {
	s := newResyncStand(t)
	s.feed(t, seqEnvelope(t, peerOther, 1, 1, `"m1"`))
	require.Equalf(t, `"m1"`, receive(t, s.sub.Conn).GetBody(), "конверт до разрыва доходит")
	s.breakBus(t)

	unreadable := seqEnvelope(t, peerOther, 2, 2, `"без mid"`)
	unreadable.Message.Id = []byte{0xff}
	log := s.resume(t, unreadable, seqEnvelope(t, peerOther, 3, 3, `"m3"`), unreadable)
	s.feed(t, seqEnvelope(t, peerOther, 4, 6, `"m6"`))

	var got []string
	for range 3 {
		m := nextLive(s.sub, 2*time.Second)
		require.NotNilf(t, m, "сообщение обязано дойти; пришло: %v, причина соединения: %v, журнал: %s",
			got, s.sub.Conn.Reason(), log)
		got = append(got, m.GetBody())
	}
	assert.Equalf(t, []string{`"m3"`, `"без mid"`, `"m6"`}, got,
		"пачка без повтора — разборчивый mid, затем неразборчивый, следом живой конверт с номером 4")
	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(), "номера пачки подряд — соединение остаётся")
	assert.Containsf(t, log, "connections=0", "разрывов в пачке нет — снятых соединений ноль: %s", log)
	dups, gaps := s.metrics.sequenceEvents()
	assert.Equalf(t, 1, dups, "повтор внутри пачки считается счётчиком")
	assert.Zerof(t, gaps, "в порядке потока номера пары идут подряд")
}

func TestResumedReplayCountsConnectionsDroppedByGap(t *testing.T) {
	s := newResyncStand(t)
	s.feed(t, seqEnvelope(t, peerOther, 1, 1, `"m1"`))
	require.Equalf(t, `"m1"`, receive(t, s.sub.Conn).GetBody(), "конверт до разрыва доходит")
	s.breakBus(t)

	log := s.resume(t, seqEnvelope(t, peerOther, 3, 3, `"m3"`))

	s.requireDropped(t, log)
	assert.Regexpf(t, `level=INFO msg="подписка на шину восстановлена[^\n]*connections=1`, log,
		"запись о восстановлении называет соединение, снятое разрывом номеров в пачке: %s", log)
}
