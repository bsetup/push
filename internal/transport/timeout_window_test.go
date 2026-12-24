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

// Партия записана в историю, но рассылка ждёт разрешения теста.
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
	resp := <-done
	r.release()
	require.NoErrorf(t, <-pub, "публикация обязана приниматься")

	require.Equalf(t, http.StatusNotModified, resp.StatusCode, "не дождавшись партии, опрос отвечает 304")
	read2, err := r.st.Store.LastID(context.Background(), "default", []channel.Ref{{Private: mustID(t, chanPrivate)}})
	require.NoErrorf(t, err, "последний mid обязан читаться")
	assert.Equalf(t, read2.String(), resp.Header.Get("Last-Message-Id"),
		"курсор — прочитанный mid, а не пустой: пустой начал бы клиента с нуля")
}

func TestLongPollShutdownDuringTimeoutReadIsNot4011(t *testing.T) {
	r := newTimeoutRig(t, nil)
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan *http.Response, 1)
	go func() { done <- r.h.do(get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)) }()
	require.Eventuallyf(t, func() bool { return r.h.core.Hub().Channels() > 0 }, wsWait, time.Millisecond,
		"опрос обязан припарковаться")
	read, pub := r.holdPartition(t, 1)
	<-read // Таймаут: курсор прочитан, опрос ждёт партию.
	reread := r.st.watchLastID()
	cancel(ErrShutdown)
	var resp *http.Response
	select {
	case <-reread:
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
