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

func TestStuckSocketWriteBlocksNeitherRegistryNorOthers(t *testing.T) {
	// Два сообщения помещаются в буфер, третье переполняет его.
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
	publish(`{"n":2}`)
	publish(`{"n":3}`)

	b := ws.mustDial(t, subscribeTargetWS(channelID(t, chanOther)+"/"+channelID(t, chanPrivate), "binaryMode=true"))
	ws.awaitSubscribed(t, 2)
	publish(`{"n":4}`)

	// require внутри Eventually не остановил бы основную горутину теста.
	var got []string
	for deadline := time.Now().Add(wsWait); !slices.Contains(got, `{"n":4}`); {
		require.Truef(t, time.Now().Before(deadline),
			"B обязан получить сообщение, пока A стоит на записи в сокет: получено %v", got)
		got = append(got, batchBodies(wsBatch(t, b))...)
	}
}
