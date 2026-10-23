package transport

import (
	"context"
	"net"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// firstConnGate — замок записи только на первом принятом соединении: остальные
// пишут свободно. Нужен там, где один подписчик стоит на записи в сокет, а
// другие обязаны жить как ни в чём не бывало.
type firstConnGate struct {
	net.Listener
	gate     *writeGate
	accepted bool
}

func (l *firstConnGate) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil || l.accepted {
		return c, err
	}
	l.accepted = true
	return gateConn{Conn: c, gate: l.gate}, nil
}

// Рассылка не пишет в сокет под блокировкой реестра соединений (NFR-24):
// подписчик A стоит на записи в сокет, его очередь полна, а реестр живёт —
// второе соединение B на том же канале регистрируется (Add берёт блокировку
// шарда канала на запись), и сообщения, опубликованные после, B получает.
// Рассылка, ждущая медленного писателя под RLock шарда, заперла бы и
// регистрацию B, и конвейер публикаций: публикация третьего сообщения не
// исполнилась бы в срок.
func TestStuckSocketWriteBlocksNeitherRegistryNorOthers(t *testing.T) {
	// Предел — шестьсот байт: сообщение стоит 263 байта и держит буфер, пока
	// стоит его запись; второе ложится в очередь, третье переполняет.
	h := newFullHarness(t, withBuffer(600), func(o *tuning) { o.WSWriteTimeout = 10 * time.Second })
	gate := newWriteGate()
	srv := httptest.NewUnstartedServer(h.handler)
	srv.Listener = &firstConnGate{Listener: srv.Listener, gate: gate}
	requests, cancel := context.WithCancelCause(context.Background())
	srv.Config.BaseContext = func(net.Listener) context.Context { return requests }
	srv.Start()
	t.Cleanup(func() {
		gate.release()
		cancel(ErrShutdown)
		srv.Close()
	})
	ws := &wsHarness{harness: h, srv: srv, stop: func() { cancel(ErrShutdown) }}

	ws.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	ws.awaitSubscribed(t, 1)

	// Публикация исполняется со сроком: рассылка, ждущая стоящего писателя,
	// не вернула бы её вовсе, и тест повис бы до таймаута пакета.
	publish := func(body string) {
		ctx, cancel := context.WithTimeout(t.Context(), wsWait)
		defer cancel()
		_, err := h.core.Publish(ctx, h.publishRequest(t, chanPrivate, body))
		require.NoErrorf(t, err, "публикация %s обязана исполняться, пока A стоит на записи в сокет", body)
	}

	gate.block()
	publish(`{"n":1}`)
	require.Eventuallyf(t, func() bool { return gate.stuck() == 1 }, wsWait, time.Millisecond,
		"писатель A обязан встать на записи в сокет")
	// Буфер A — два сообщения: первое в записи, второе в очереди, третье
	// переполняет.
	publish(`{"n":2}`)
	publish(`{"n":3}`)

	b := ws.mustDial(t, subscribeTargetWS(channelID(t, chanOther)+"/"+channelID(t, chanPrivate), "binaryMode=true"))
	ws.awaitSubscribed(t, 2)
	publish(`{"n":4}`)

	// Кадры читаются в горутине теста: require из условия Eventually, которое
	// testify зовёт в своей горутине, тест не остановил бы.
	var got []string
	for deadline := time.Now().Add(wsWait); !slices.Contains(got, `{"n":4}`); {
		require.Truef(t, time.Now().Before(deadline),
			"B обязан получить сообщение, пока A стоит на записи в сокет: получено %v", got)
		got = append(got, batchBodies(wsBatch(t, b))...)
	}
}
