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

// Остановка процесса обязана дождаться живых WebSocket-сессий. Их
// http.Server.Shutdown не ждёт вовсе: соединение перехвачено (hijacked), и
// сервер про него больше не знает, — а вернуться из Run раньше, чем писатель
// отправил кадр закрытия, значит оборвать связь вместо 1001 (ADR-0007).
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

// Процесс без единого соединения не должен задерживать остановку ни на что.
func TestWaitSessionsReturnsImmediatelyWithoutSessions(t *testing.T) {
	h := newFullHarness(t)

	assert.NoErrorf(t, h.server.WaitSessions(t.Context()),
		"ожидание без живых сессий обязано возвращаться сразу")
}

// Запись в сокет ограничена по времени: клиент, переставший читать, набивает
// окно TCP, и без срока писатель завис бы на Write навсегда — вместе с
// соединением, его буфером и сессией. Переполнение буфера (ADR-0005) этот
// случай не ловит: очередь пуста, потому что сообщение уже забрал писатель.
//
// Наблюдается это со стороны клиента: замок теста держит запись ниже
// библиотеки, в самом net.Conn, поэтому вернуться из Write сервер не может — но
// по истечении срока он рвёт соединение, и клиент видит обрыв, а не тишину.
//
// Клиент, переставший читать, — отказ, видимый эксплуатанту: запись warn и
// счётчик websocket_errors_total{op="write"} (П6-15); до шага 23 это была
// запись debug.
func TestWriterGivesUpOnStuckSocket(t *testing.T) {
	gate := newWriteGate()
	spy := &metricsSpy{}
	h := newWSHarnessOn(t, gate, withMetrics(spy), func(o *tuning) { o.WSWriteTimeout = 100 * time.Millisecond })
	c := h.mustDial(t, wsTarget(t, chanPrivate))

	// Подписка обязана дойти до реестра: иначе публикация никого не найдёт, и
	// писатель не дойдёт до записи вовсе.
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 1 }, wsWait, time.Millisecond,
		"соединение обязано зарегистрироваться в реестре")

	gate.block()
	h.publishFast(t, chanPrivate, "клиент это уже не прочитает")

	// Срок чтения заведомо больше срока записи: иначе «сервер не оборвал связь»
	// было бы неотличимо от «тест не дождался».
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)

	require.Errorf(t, err, "сервер обязан оборвать соединение, в которое не смог записать за отведённый срок")
	require.NotErrorIsf(t, err, context.DeadlineExceeded,
		"обрыв обязан прийти от сервера по его сроку записи, а не по сроку ожидания теста: %v", err)
	// Замок держит Write ниже библиотеки, и вернуться из него писатель может
	// только после снятия замка — тогда он и пишет, почему кадр не ушёл.
	gate.release()
	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("клиент не читает: кадр не записан в отведённый срок, соединение обрывается")
		return ok
	}, wsWait, time.Millisecond, "отказ записи по сроку обязан оставить запись warn, лог: %v", h.logs.all())
	assert.Containsf(t, spy.websocketFailures(), wsOpWrite, "отказ записи по сроку обязан считаться метрикой")
}

// Сессия встаёт на учёт до ответа 101, а не после: остановка, у которой
// http.Server.Shutdown уже вернулся (соединение перехвачено), иначе не видела
// сессию между 101 и учётом и завершала процесс, не дождавшись её кадра
// закрытия (П11-11). Окно ставит точка остановки acceptPause — сразу за
// апгрейдом.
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

// Закрытие не ждёт ответного кадра молчащего клиента дольше короткого срока:
// библиотека ждёт его до пяти секунд, и остановка с таким клиентом затягивалась
// на них сверх shutdown_delay (П6-04). Клиент здесь — голый сокет после
// рукопожатия, который ничего не читает и на закрытие не отвечает.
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

// upgradeRaw проходит рукопожатие вручную и ничего больше не читает.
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
