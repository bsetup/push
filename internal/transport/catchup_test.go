package transport

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

func readBodies(t *testing.T, read func() []string, last string, want int) []string {
	t.Helper()
	var got []string
	for len(got) < want && !slices.Contains(got, last) {
		got = append(got, read()...)
	}
	return got
}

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

// Превышение буфера проверяет push.TestSlowHistoryReadDoesNotOverflowWriterBuffer: через TCP нельзя дождаться сборщика.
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

func TestLongPollTimeoutReadsLastIDOfUniqueChannels(t *testing.T) {
	h, st := hookHarness(t)
	id := channelID(t, chanPrivate)

	resp := h.do(get(t, subscribeTargetRaw(id+"/"+id)))
	require.Equalf(t, 304, resp.StatusCode, "опрос без сообщений отвечает по таймауту 304")
	require.NoError(t, resp.Body.Close())

	assert.Lenf(t, st.lastIDRefs(), 1, "последний mid читается по каждому каналу подписки один раз")
}

func TestLongPollTimeoutWithoutCursorDoesNotSkipPartitionSeenByLastID(t *testing.T) {
	h, st := hookHarness(t)
	h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriber(t, chanPrivate)
	stored, release := st.gateStored()
	t.Cleanup(release)
	read := st.watchLastID()
	pub := h.publishAsync(t, chanPrivate, `"m"`)
	<-stored
	<-read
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

func TestLongPollResyncedDuringHistoryReadAnswersWithCursor(t *testing.T) {
	var st *hookStore
	h := newFullHarness(t, func(o *tuning) {
		o.PollTimeout = time.Minute
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateSince()
	t.Cleanup(release)
	done := make(chan *http.Response, 1)
	target := subscribeTarget(t, chanPrivate, "mid="+seed.String())
	go func() { done <- h.do(get(t, target)) }()
	<-held
	h.publishFast(t, chanPrivate, `"за чтение истории"`)
	require.Equalf(t, 1, h.core.Hub().Resync(), "опрос, читающий историю, обязан сняться восстановлением шины")
	release()

	select {
	case resp := <-done:
		got := body(t, resp)
		assert.Equalf(t, http.StatusNotModified, resp.StatusCode,
			"опрос отвечает как по таймауту, не отдавая собранного за чтение (тело %q)", got)
		assert.Equalf(t, seed.String(), resp.Header.Get("Last-Message-Id"),
			"курсор — переданный клиентом: следующий опрос докачает всё после него")
	case <-time.After(wsWait):
		t.Fatal("опрос обязан ответить сразу после восстановления шины, не дожидаясь таймаута")
	}
}

func TestWebSocketResyncedDuringHistoryReadClosesWithoutBacklog(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateSince()
	t.Cleanup(release)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	<-held
	h.publishFast(t, chanPrivate, `"за чтение истории"`)
	require.Equalf(t, 1, h.core.Hub().Resync(), "подписка, читающая историю, обязана сняться восстановлением шины")
	release()

	_, data, err := read(t, c)
	assert.Equalf(t, websocket.StatusServiceRestart, websocket.CloseStatus(err),
		"соединение закрывается кодом 1012, не отдавая собранного за чтение (%q): %v", data, err)
}
