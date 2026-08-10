package transport

import (
	"context"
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
func TestWriterGivesUpOnStuckSocket(t *testing.T) {
	gate := newWriteGate()
	h := newWSHarnessOn(t, gate, func(o *tuning) { o.WSWriteTimeout = 100 * time.Millisecond })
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
	assert.NotErrorIsf(t, err, context.DeadlineExceeded,
		"обрыв обязан прийти от сервера по его сроку записи, а не по сроку ожидания теста: %v", err)
}
