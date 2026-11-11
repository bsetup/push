package transport

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Окно ответа опроса без курсора по таймауту (Ф-В7): последний mid читается с
// ожиданием партии, видимой в чтении, и за это ожидание с соединением
// случается то же, что с ожидающим опросом, — пришло сообщение, буфер
// переполнился, соединение вытеснено, процесс останавливается. Каждый исход
// обязан кончаться так же, как у Next, а курсор ответа — не перешагивать
// сообщение, которое клиенту не отдано.

// timeoutRig — опрос без курсора, дождавшийся таймаута, и партия на задвижке
// после записи: курсор читается, когда партия уже в истории, а рассылка
// идёт, только когда тест её отпустит.
type timeoutRig struct {
	h       *harness
	st      *hookStore
	release func()
}

func newTimeoutRig(t *testing.T, tune func(*tuning)) *timeoutRig {
	t.Helper()
	var st *hookStore
	h := newFullHarness(t, func(o *tuning) {
		o.PollTimeout = 300 * time.Millisecond
		if tune != nil {
			tune(o)
		}
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	h.publish(t, chanPrivate, `"seed"`, 3600)
	return &timeoutRig{h: h, st: st}
}

// holdPartition публикует батч из n сохраняемых сообщений и держит его партию
// после записи; возвращает сигнал «курсор прочитан» и исход публикации.
func (r *timeoutRig) holdPartition(t *testing.T, n int) (read <-chan struct{}, published <-chan error) {
	t.Helper()
	stored, release := r.st.gateStored()
	t.Cleanup(release)
	r.release = release
	read = r.st.watchLastID()
	pub := make(chan error, 1)
	req := r.h.burstRequest(t, chanPrivate, n, 3600)
	go func() {
		_, err := r.h.core.Publish(context.Background(), req)
		pub <- err
	}()
	<-stored
	return read, pub
}

// Партия больше буфера опроса переполняет его, пока опрос ждёт её после чтения
// курсора. Как у Next при переполнении: опрос отвечает первым сообщением,
// попавшим в очередь, а остальные сохранённые следующий опрос докачивает по
// его mid. До исправления ответ был 304 с курсором за партией, и все двадцать
// сообщений клиент терял.
func TestLongPollTimeoutOverflowDuringPartitionAnswersFirstMessage(t *testing.T) {
	r := newTimeoutRig(t, func(o *tuning) { o.BufferBytes = 256 })
	done := r.h.subscriber(t, chanPrivate)
	read, pub := r.holdPartition(t, 20)
	<-read
	r.release()
	resp := <-done
	require.NoErrorf(t, <-pub, "публикация партии обязана приниматься")

	require.Equalf(t, http.StatusOK, resp.StatusCode, "переполненный опрос отвечает тем, что успело попасть в очередь")
	got := frames(t, resp)
	require.Lenf(t, got, 1, "опрос отвечает одним сообщением")
	assert.Equalf(t, `{"n":0}`, got[0].Text, "первым — первое сообщение партии")
	rest := r.h.catchUp(t, chanPrivate, got[0].MID)
	assert.Lenf(t, rest, 19, "остальные девятнадцать следующий опрос докачивает по mid ответа: %v", rest)
	_, overflowed := r.h.logs.find("соединение закрыто реестром")
	assert.Truef(t, overflowed, "сценарий обязан переполнить буфер опроса")
}

// Вытесненный лимитом канала, пока ждал партию, опрос отвечает 4029, как
// вытесненный в Next, а не 304 с курсором за сообщением, которое ушло новому
// соединению той же пары.
func TestLongPollTimeoutEvictedDuringPartitionAnswers4029(t *testing.T) {
	r := newTimeoutRig(t, func(o *tuning) { o.Limits.MaxConnPerChannel = 1 })
	pair := channelPair(t, chanPrivate, chanPublic)
	done := r.h.subscriberRaw(t, pair)
	read, pub := r.holdPartition(t, 1)
	<-read
	second := make(chan *http.Response, 1)
	go func() { second <- r.h.do(get(t, subscribeTargetRaw(pair))) }()
	require.Eventuallyf(t, func() bool { _, ok := r.h.logs.find("соединение закрыто реестром"); return ok },
		2*time.Second, time.Millisecond, "второй опрос той же пары обязан вытеснить первый")
	r.release()
	resp := <-done
	require.NoErrorf(t, <-pub, "публикация обязана приниматься")

	assert.Equalf(
		t,
		http.StatusTooManyRequests,
		resp.StatusCode,
		"вытесненный за ожидание партии опрос отвечает 4029 → 429",
	)
	assert.Equalf(t, protocol.CodeTooManyConnections.StatusText(), body(t, resp),
		"вытесненный за ожидание партии опрос отвечает кодом 4029, а не курсором")
	assert.Equalf(t, []string{`{"n":0}`}, bodies(frames(t, <-second)), "сообщение дошло до нового соединения пары")
}

// Ветка остановки: опрос, отменённый остановкой процесса, читает курсор с
// ожиданием партии так же, как по таймауту, и отвечает пришедшим за ожидание
// сообщением, а не курсором за ним.
func TestLongPollOnShutdownAnswersMessageArrivedDuringPartition(t *testing.T) {
	r := newTimeoutRig(t, func(o *tuning) { o.PollTimeout = time.Minute })
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- r.h.do(get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)) }()
	require.Eventuallyf(t, func() bool { return r.h.core.Hub().Channels() > 0 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться")
	read, pub := r.holdPartition(t, 1)
	cancel(ErrShutdown)
	<-read
	r.release()
	resp := <-done
	require.NoErrorf(t, <-pub, "публикация обязана приниматься")

	require.Equalf(t, http.StatusOK, resp.StatusCode, "на остановке опрос отвечает пришедшим за ожидание партии")
	assert.Equalf(t, []string{`{"n":0}`}, bodies(frames(t, resp)), "отдаётся сообщение партии")
}

// На остановке ожидание партии ограничено сроком чтения курсора (lastIDGrace).
// Не дождавшись, опрос отдаёт прочитанный mid, а не пустой курсор: пустой
// начал бы клиента с нуля, и он потерял бы всё до своего возвращения, а
// прочитанный теряет только неразосланное этой партии (вне гарантии второй
// поправки ADR-0039).
func TestLongPollOnShutdownBeyondGraceKeepsReadCursor(t *testing.T) {
	r := newTimeoutRig(t, func(o *tuning) { o.PollTimeout = time.Minute })
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- r.h.do(get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)) }()
	require.Eventuallyf(t, func() bool { return r.h.core.Hub().Channels() > 0 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться")
	read, pub := r.holdPartition(t, 1)
	cancel(ErrShutdown)
	<-read
	resp := <-done // партия держится дольше срока чтения курсора
	r.release()
	require.NoErrorf(t, <-pub, "публикация обязана приниматься")

	require.Equalf(t, http.StatusNotModified, resp.StatusCode, "не дождавшись партии, опрос отвечает 304")
	read2, err := r.st.Store.LastID(context.Background(), "default", []channel.Ref{{Private: mustID(t, chanPrivate)}})
	require.NoErrorf(t, err, "последний mid обязан читаться")
	assert.Equalf(t, read2.String(), resp.Header.Get("Last-Message-Id"),
		"курсор — прочитанный mid, а не пустой: пустой начал бы клиента с нуля")
}

// Остановка, пришедшая, пока опрос по таймауту ждёт партию, видимую в чтении
// курсора, — та же остановка: ответ уходит клиенту, и в нём пришедшее за
// ожидание сообщение или курсор, а не 4011. Отмена прерывает ожидание партии,
// и до исправления ветка таймаута отдавала её отказ клиенту как отказ чтения
// истории — 400 «4011» вместо ответа, ради которого остановка и ждёт опрос.
func TestLongPollShutdownDuringTimeoutReadIsNot4011(t *testing.T) {
	r := newTimeoutRig(t, nil)
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- r.h.do(get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)) }()
	require.Eventuallyf(t, func() bool { return r.h.core.Hub().Channels() > 0 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться")
	read, pub := r.holdPartition(t, 1)
	<-read // таймаут: курсор прочитан, опрос ждёт партию
	reread := r.st.watchLastID()
	cancel(ErrShutdown)
	var resp *http.Response
	select {
	case <-reread:
		// Курсор перечитан на остановке — партия отпускается, пока её ждут.
		r.release()
		resp = <-done
	case resp = <-done:
		r.release()
	}
	require.NoErrorf(t, <-pub, "публикация обязана приниматься")

	text := body(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"остановка посреди чтения курсора — ответ пришедшим сообщением, а не отказ: %q", text)
	got, err := protocol.DecodeLegacy(text)
	require.NoErrorf(t, err, "тело ответа опроса обязано быть легаси-потоком: %q", text)
	assert.Equalf(t, []string{`{"n":0}`}, bodies(got), "отдаётся сообщение партии")
}
