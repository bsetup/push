package transport

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Подписка встаёт в реестр раньше чтения истории (I2, ADR-0039) глазами
// транспортов: живой поток может принести то, что уже ушло докачкой, и
// клиент обязан получить это один раз; долгое чтение истории не обязано
// стоить соединению буфера писателя.

// readBodies читает кадры легаси-потока, пока не наберётся want тел или не
// придёт тело last.
func readBodies(t *testing.T, read func() []string, last string, want int) []string {
	t.Helper()
	var got []string
	for len(got) < want && !slices.Contains(got, last) {
		got = append(got, read()...)
	}
	return got
}

// Сообщение, отданное WebSocket-клиенту докачкой, не приходит ему второй раз
// живьём: подписка встала в реестр раньше партии B, историю прочитала, когда
// B уже лёг в неё, а разослан B — уже после этого. Докачка уходит, когда
// партия B разослана: её живая копия к тому времени уже у подписки.
func TestWebSocketGetsMessageFromBacklogAndLiveOnce(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	readHeld, releaseRead := st.gateRead()
	t.Cleanup(releaseRead)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	<-readHeld
	held, release := st.gateStored()
	t.Cleanup(release)
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held
	releaseRead()
	release()
	next := func() []string {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "кадр обязан прийти")
		fs, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		return bodies(fs)
	}
	require.Equalf(t, []string{`"B"`}, next(), "первый кадр — докачка: B уже в истории")
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	h.publishFast(t, chanPrivate, `"C"`)

	assert.Equalf(t, []string{`"C"`}, readBodies(t, next, `"C"`, 1),
		"живая копия B, уже отданного докачкой, клиенту не уходит — следом приходит только C")
}

// Живое, пришедшее за время долгого чтения истории, WebSocket-клиент получает
// докачкой — по разу и по порядку, — а соединение остаётся живым. Сообщений
// ровно столько, сколько вмещает буфер писателя: больше буфера подряд
// переживает только сборщик, получивший процессор между рассылками, а
// дождаться его через живой TCP нечем. Что сборщик забирает живое за время
// чтения и буфер не переполняется, детерминированно доказывает
// push.TestSlowHistoryReadDoesNotOverflowWriterBuffer (synctest); здесь —
// что транспорт отдаёт собранное клиенту.
func TestWebSocketSurvivesSlowHistoryRead(t *testing.T) {
	const buffer = 4
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.BufferBytes = buffer * protocol.NewOutgoing(&pb.OutgoingMessage{Body: `"m0"`}).Size()
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateSince()
	t.Cleanup(release)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	<-held
	var want []string
	for i := range buffer {
		body := fmt.Sprintf(`"m%d"`, i)
		h.publishFast(t, chanPrivate, body)
		want = append(want, body)
	}
	release()

	var got []string
	next := func() []string {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "соединение обязано пережить долгое чтение истории; получено: %v", got)
		fs, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		got = append(got, bodies(fs)...)
		return bodies(fs)
	}
	assert.Equalf(t, want, readBodies(t, next, want[len(want)-1], len(want)),
		"всё пришедшее за время чтения истории доходит по разу и по порядку")
}

// Long-polling не отдаёт повторно сообщение своего курсора: B ушёл клиенту
// докачкой, и следующий опрос с курсором B ждёт нового, а не получает B ещё
// раз. Первый опрос встаёт в реестр раньше партии B и читает историю, когда B
// уже в ней, а разослан ещё нет; ответ уходит, когда партия B разослана, —
// живая копия B к тому времени собрана первым опросом, а не лежит
// для второго. Второй опрос с курсором B ждёт следующего сообщения.
func TestLongPollDoesNotRepeatCursorMessage(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	readHeld, releaseRead := st.gateRead()
	t.Cleanup(releaseRead)
	first := make(chan *http.Response, 1)
	target := subscribeTarget(t, chanPrivate, "mid="+seed.String())
	go func() { first <- h.do(get(t, target)) }()
	<-readHeld
	held, release := st.gateStored()
	t.Cleanup(release)
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held
	releaseRead()
	release()

	got := frames(t, <-first)
	require.Equalf(t, []string{`"B"`}, bodies(got), "докачка отдаёт B, лежащий в истории, один раз")
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")

	done := make(chan *http.Response, 1)
	next := subscribeTargetRaw(channelID(t, chanPrivate), "mid="+got[len(got)-1].MID.String())
	go func() { done <- h.do(get(t, next)) }()
	giveRegistration(func() bool { return h.core.Hub().Channels() > 0 })
	h.publishFast(t, chanPrivate, `"C"`)

	assert.Equalf(t, []string{`"C"`}, bodies(frames(t, <-done)),
		"опрос с курсором B отвечает следующим сообщением, а не живой копией B")
}

// Таймаут опроса без курсора читает последний mid по каналам подписки без
// повторов: повторы убираются до всех шагов (ADR-0037,
// docs/compatibility.md §1.5), и чтение истории по ним не исключение.
func TestLongPollTimeoutReadsLastIDOfUniqueChannels(t *testing.T) {
	h, st := hookHarness(t)
	id := channelID(t, chanPrivate)

	resp := h.do(get(t, subscribeTargetRaw(id+"/"+id)))
	require.Equalf(t, 304, resp.StatusCode, "опрос без сообщений отвечает по таймауту 304")
	require.NoError(t, resp.Body.Close())

	assert.Lenf(t, st.lastIDRefs(), 1, "последний mid читается по каждому каналу подписки один раз")
}

// Опрос без курсора, дождавшийся таймаута, отвечает 304 с Last-Message-Id из
// истории — и курсор этот клиент возьмёт следующим запросом. Партия,
// зафиксированная, но ещё не разосланная, в истории уже видна: её рассылка
// приходит в соединение, которое опрос снимает, а курсор клиента уходит за
// неё — та же гонка истории и рассылки, что у докачки выше. Чтение последнего
// mid дожидается партии, а опрос отвечает пришедшим за это время сообщением,
// а не курсором за ним.
func TestLongPollTimeoutWithoutCursorDoesNotSkipPartitionSeenByLastID(t *testing.T) {
	h, st := hookHarness(t)
	h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriber(t, chanPrivate)
	stored, release := st.gateStored()
	t.Cleanup(release)
	read := st.watchLastID()
	pub := h.publishAsync(t, chanPrivate, `"m"`)
	<-stored
	<-read // опрос дождался таймаута и прочитал последний mid: m в нём уже есть
	release()
	resp := <-done
	require.NoErrorf(t, <-pub, "публикация m обязана приниматься")

	switch resp.StatusCode {
	case http.StatusOK:
		assert.Emptyf(t, resp.Header.Get("Expires"), "ответ сообщением — не ответ 304: заголовка Expires у него нет")
		assert.Equalf(t, []string{`"m"`}, bodies(frames(t, resp)), "опрос отвечает сообщением, пришедшим за время чтения")
	case http.StatusNotModified:
		cursor, err := protocol.ParseMessageID(resp.Header.Get("Last-Message-Id"))
		require.NoErrorf(t, err, "курсор ответа 304 обязан разбираться")
		require.NoError(t, resp.Body.Close())
		assert.Containsf(
			t,
			h.catchUp(t, chanPrivate, cursor),
			`"m"`,
			"ответ 304 с курсором %s: m в Last-Message-Id уже учтён, а клиенту не доставлен — следующий опрос его не получит",
			cursor,
		)
	default:
		t.Fatalf("опрос обязан ответить 200 или 304, получено %d", resp.StatusCode)
	}
}
