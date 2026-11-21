package push

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
)

// resume ставит в поток шины отметку Resumed с пачкой missed, дожидается,
// пока ядро её разберёт, и отдаёт журнал с этой отметки. Следующий конверт
// (собственный, ядро его пропускает) принимается только после разбора
// отметки.
func (s *resyncStand) resume(t *testing.T, missed ...Envelope) string {
	t.Helper()
	before := len(s.sink.String())
	s.bus.stream <- Envelope{Resumed: true, Missed: missed}
	s.bus.stream <- Envelope{Origin: testOrigin}
	return s.sink.String()[before:]
}

// envelope — конверт издателя origin с сообщением номер n в приватный канал
// подписки стенда.
func envelope(t *testing.T, origin string, n uint64, body string) Envelope {
	t.Helper()
	return Envelope{
		Origin:  origin,
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: numbered(t, n, body),
	}
}

// Отметка Resumed размораживает знание о других инстансах, не снимая
// соединений. Сосед был в реестре до разрыва; после восстановления с
// доказанной непрерывностью реестр перечитан, и соседа в нём нет. Следующий
// разрыв, после которого непрерывность не доказана, соединений не снимает:
// процесс доказанно один. Без размораживания перечитывание пропало бы, и
// второй разрыв снял бы соединения по знанию, устаревшему на целый разрыв.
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

// Пачка Resumed идёт в порядке потока, а он у разных издателей расходится с
// порядком mid: mid выдаёт общий счётчик при фиксации, а на шину конверт
// уходит позже, своей горутиной издателя. Ядро рассылает пачку по
// возрастанию mid. Long-polling отвечает первым пришедшим сообщением, и
// клиент переподключается с его mid: первым обязан прийти наименьший
// пропущенный, иначе меньшие mid пачки клиент не получил бы ни живьём, ни
// докачкой.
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

// Собственный конверт в пачке Resumed отбрасывается, как и в потоке:
// локальным соединениям сообщение доставлено при публикации, и второй раз
// ушло бы тем же сокетам (FR-38). Драйвер отбрасывает такие сам, но ядро на
// чужую реализацию не полагается.
func TestResumedReplaySkipsOwnEnvelopes(t *testing.T) {
	s := newResyncStand(t)
	s.breakBus(t)

	log := s.resume(t, envelope(t, testOrigin, 2, `"эхо"`), envelope(t, peerOther, 3, `"с чужого"`))

	assert.Equalf(t, `"с чужого"`, receive(t, s.sub.Conn).GetBody(),
		"собственный конверт пачки не возвращается подписчику, журнал: %s", log)
	assert.Containsf(t, log, "envelopes=1", "запись считает разосланные конверты, без собственного: %s", log)
}

// Конверт с неразборчивым mid расходится последним в пачке. Опрос
// long-polling, получивший его первым, ответил бы пустым Last-Message-Id:
// клиент потерял бы курсор, а с ним и остаток пачки.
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

// Номера пачки Resumed сверяются в порядке потока, до сортировки по mid:
// издатель нумерует конверты в порядке отправки, а сортировка ставит конверт с
// неразборчивым mid последним и тем меняет порядок пары. Сверка после
// сортировки увидела бы на m3 разрыв (ждали номер 2) и сняла бы соединения, а
// конверт номер 2 отбросила бы повтором. Так же порядок пары меняет откат
// счётчика хранилища, если mid пошёл назад. Повтор внутри пачки отбрасывается,
// уцелевшие расходятся по возрастанию mid, и учёт продолжается следующим
// конвертом.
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

// Разрыв номеров внутри пачки Resumed снимает соединения арендатора, как и в
// потоке, а запись о восстановлении называет число снятых: «соединения
// остаются» без него читалось бы как «никто не снят».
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
