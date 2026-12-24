package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaitSessionsBlocksWhileWebSocketIsAlive(t *testing.T) {
	h := newWSHarness(t)
	c := h.mustDial(t, wsTarget(t, chanPrivate))

	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.Errorf(t, h.server.WaitSessions(short),
		"ожидание обязано упереться в срок, пока сессия жива")

	require.NoError(t, c.CloseNow())

	long, cancelLong := context.WithTimeout(t.Context(), wsWait)
	defer cancelLong()
	assert.NoErrorf(t, h.server.WaitSessions(long),
		"после ухода клиента ожидание обязано завершиться без срыва срока")
}

func TestWaitSessionsReturnsImmediatelyWithoutSessions(t *testing.T) {
	h := newFullHarness(t)

	assert.NoErrorf(t, h.server.WaitSessions(t.Context()),
		"ожидание без живых сессий обязано возвращаться сразу")
}

func TestWriterGivesUpOnStuckSocket(t *testing.T) {
	gate := newWriteGate()
	spy := &metricsSpy{}
	h := newWSHarnessOn(t, gate, withMetrics(spy), func(o *tuning) { o.WSWriteTimeout = 100 * time.Millisecond })
	c := h.mustDial(t, wsTarget(t, chanPrivate))

	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"соединение обязано зарегистрироваться в реестре")

	gate.block()
	h.publishFast(t, chanPrivate, "клиент это уже не прочитает")

	// Срок чтения больше срока записи, чтобы различить таймауты клиента и сервера.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)

	require.Errorf(t, err, "сервер обязан оборвать соединение, в которое не смог записать за отведённый срок")
	require.NotErrorIsf(t, err, context.DeadlineExceeded,
		"обрыв обязан прийти от сервера по его сроку записи, а не по сроку ожидания теста: %v", err)
	// Заблокированный Write возвращается и пишет отказ только после release.
	gate.release()
	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("клиент не читает: кадр не записан в отведённый срок, соединение обрывается")
		return ok
	}, wsWait, time.Millisecond, "отказ записи по сроку обязан оставить запись warn, лог: %v", h.logs.all())
	assert.Containsf(t, spy.websocketFailures(), wsOpWrite, "отказ записи по сроку обязан считаться метрикой")
}

func TestSessionIsCountedBeforeUpgradeAnswer(t *testing.T) {
	h := newWSHarness(t)
	upgraded := make(chan struct{})
	release := make(chan struct{})
	h.server.acceptPause = func() {
		close(upgraded)
		<-release
	}
	t.Cleanup(func() { close(release) })

	go func() {
		c, _, err := h.dial(t, wsTarget(t, chanPrivate), nil)
		if err == nil {
			_ = c.CloseNow()
		}
	}()
	select {
	case <-upgraded:
	case <-time.After(wsWait):
		t.Fatal("апгрейд не дошёл до точки остановки")
	}

	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	assert.ErrorIsf(t, h.server.WaitSessions(short), context.DeadlineExceeded,
		"сессия, уже ответившая 101, обязана быть на учёте: остановка ждёт её кадра закрытия")
}

// Голый сокет не отвечает на close автоматически, в отличие от клиента библиотеки.
func TestWebSocketCloseDoesNotWaitForSilentPeer(t *testing.T) {
	h := newWSHarness(t)
	c, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	require.NoErrorf(t, err, "соединение со слушателем")
	t.Cleanup(func() { _ = c.Close() })
	require.NoErrorf(t, upgradeRaw(c, h.srv.Listener.Addr().String(), wsTarget(t, chanPrivate)), "рукопожатие")
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"подписка обязана встать в реестр")

	start := time.Now()
	h.stop()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoErrorf(t, h.server.WaitSessions(ctx), "сессия обязана закончиться")

	assert.Lessf(t, time.Since(start), 3*time.Second,
		"закрытие с молчащим клиентом обязано уложиться в короткий срок, а не в пять секунд библиотеки")
}

func upgradeRaw(c net.Conn, host, target string) error {
	request := "GET " + target + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: AQIDBAUGBwgJCgsMDQ4PEC==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(c, request); err != nil {
		return err
	}
	head := make([]byte, 0, 512)
	buf := make([]byte, 1)
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		if _, err := c.Read(buf); err != nil {
			return err
		}
		head = append(head, buf[0])
	}
	if !bytes.HasPrefix(head, []byte("HTTP/1.1 101")) {
		return fmt.Errorf("апгрейд не состоялся: %q", head)
	}
	return nil
}
