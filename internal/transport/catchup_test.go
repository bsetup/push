package transport

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Подписка встаёт в реестр раньше чтения истории (I2, ADR-0039) глазами
// транспортов: живой поток может принести то, что уже ушло докачкой, и
// клиент обязан получить это один раз; долгое чтение истории не обязано
// стоить соединению буфера писателя.

// readBodies читает кадры легаси-потока, пока не наберётся want тел или не
// придёт тело last.
func readBodies(t *testing.T, h *wsHarness, read func() []string, last string, want int) []string {
	t.Helper()
	var got []string
	for len(got) < want && !slices.Contains(got, last) {
		got = append(got, read()...)
	}
	return got
}

// Сообщение, отданное WebSocket-клиенту докачкой, не приходит ему второй раз
// живьём: B лёг в историю раньше подписки, а разослан — уже после неё.
func TestWebSocketGetsMessageFromBacklogAndLiveOnce(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateStored()
	t.Cleanup(release)
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	next := func() []string {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "кадр обязан прийти")
		fs, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		return bodies(fs)
	}
	require.Equalf(t, []string{`"B"`}, next(), "первый кадр — докачка: B уже в истории")

	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	h.publishFast(t, chanPrivate, `"C"`)

	assert.Equalf(t, []string{`"C"`}, readBodies(t, h, next, `"C"`, 1),
		"живая копия B, уже отданного докачкой, клиенту не уходит — следом приходит только C")
}

// Долгое чтение истории не закрывает WebSocket переполнением буфера писателя:
// десять сообщений за время чтения при буфере в четыре доходят по разу и по
// порядку, соединение живо.
func TestWebSocketSurvivesSlowHistoryRead(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Buffer = 4
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateSince()
	t.Cleanup(release)
	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	<-held
	var want []string
	for i := range 10 {
		body := fmt.Sprintf(`"m%d"`, i)
		h.publishFast(t, chanPrivate, body)
		want = append(want, body)
	}
	release()

	next := func() []string {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "соединение обязано пережить долгое чтение истории; получено: %v", want)
		fs, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		return bodies(fs)
	}
	assert.Equalf(t, want, readBodies(t, h, next, want[len(want)-1], len(want)),
		"всё пришедшее за время чтения истории доходит по разу и по порядку")
}

// Long-polling не отдаёт повторно сообщение своего курсора: B ушёл клиенту
// докачкой раньше, чем был разослан, и следующий опрос с курсором B ждёт
// нового, а не получает B ещё раз.
func TestLongPollDoesNotRepeatCursorMessage(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateStored()
	t.Cleanup(release)
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	got := frames(t, h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+seed.String()))))
	require.Equalf(t, []string{`"B"`}, bodies(got), "докачка отдаёт B, уже лежащий в истории")

	done := h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+got[len(got)-1].MID.String())
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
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
