//go:build load

package transport

import (
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// net.Pipe исключает буфер ядра между писателем и медленным клиентом.
// Сценарий запускается отдельно: соседние соединения искажают замер кучи.
func TestSlowClientsKeepMemoryBounded(t *testing.T) {
	const (
		messages = 200
		body     = 16 << 10
		readStep = 1 << 10
		readEach = 10 * time.Millisecond
	)
	clients := envInt(t, "BSPUSH_LOAD_SLOW", 1000)
	buffer := int64(envInt(t, "BSPUSH_LOAD_BUFFER", 128<<10))

	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy), func(o *tuning) {
		o.Logger = discardLogger()
		o.PingInterval = loadPing
		o.BufferBytes = buffer
		o.Limits.MaxMessagesPerRequest = messages
	})
	ln := newPipeListener()
	serveLoad(t, h.handler, ln)

	// Общий канал исключает копию сообщения на каждого клиента.
	// Медленное чтение удерживает собранный кадр каждого соединения в памяти.
	target := loadTarget(t, 0)
	var (
		closed, warmed atomic.Int64
		slow           = make(chan struct{})
		readers        sync.WaitGroup
	)
	conns := make([]net.Conn, 0, clients)
	for i := range clients {
		c := ln.dial()
		require.NoErrorf(t, rawUpgrade(t, c, "load", target), "клиент %d не прошёл рукопожатие", i)
		conns = append(conns, c)
		readers.Add(1)
		go func() {
			defer readers.Done()
			buf := make([]byte, readStep)
			first := true
			for {
				if _, err := c.Read(buf); err != nil {
					closed.Add(1)
					return
				}
				if first {
					first = false
					warmed.Add(1)
				}
				select {
				case <-slow:
					time.Sleep(readEach)
				default:
				}
			}
		}()
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
		readers.Wait()
	})
	require.Eventuallyf(t, func() bool { opened, _ := spy.connections(); return len(opened) == clients },
		time.Minute, 10*time.Millisecond, "все %d клиентов обязаны подписаться", clients)

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	var (
		peakHeap, peakStack atomic.Uint64
		sampling            = make(chan struct{})
		sampled             sync.WaitGroup
	)
	sampled.Add(1)
	go func() {
		defer sampled.Done()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peakHeap.Load() {
				peakHeap.Store(m.HeapInuse)
			}
			if m.StackInuse > peakStack.Load() {
				peakStack.Store(m.StackInuse)
			}
			select {
			case <-sampling:
				return
			case <-tick.C:
			}
		}
	}()

	start := time.Now()
	_, err := h.core.Publish(t.Context(), loadPublication(t, h, `"открывает окно"`))
	require.NoErrorf(t, err, "первая публикация обязана проходить")
	require.Eventuallyf(t, func() bool { return warmed.Load() == int64(clients) }, time.Minute, time.Millisecond,
		"первое сообщение обязано дойти до всех %d клиентов, дошло до %d", clients, warmed.Load())
	close(slow)
	payload := `"` + strings.Repeat("x", body-2) + `"`
	burst := loadPublication(t, h, payload)
	list := burst.Batch.GetRequests()[0].GetIncomingMessages()
	for range messages - 1 {
		list.Messages = append(
			list.Messages,
			&pb.IncomingMessage{Receivers: list.GetMessages()[0].GetReceivers(), Body: payload},
		)
	}
	_, err = h.core.Publish(t.Context(), burst)
	require.NoErrorf(t, err, "всплеск обязан публиковаться")
	// Срок учитывает задержку обработки тысячи соединений.
	_ = assert.Eventuallyf(t, func() bool { return closed.Load() == int64(clients) }, 30*time.Second, 50*time.Millisecond,
		"медленные клиенты обязаны быть закрыты переполнением буфера, закрыто %d из %d", closed.Load(), clients)
	close(sampling)
	sampled.Wait()

	limit := uint64(float64(clients)*float64(buffer)*1.2) + 64<<20
	peak := peakHeap.Load()
	t.Logf("клиентов %d, буфер %s, сообщений %d по %s за %s", clients, mib(uint64(buffer)), messages, mib(body),
		time.Since(start).Round(time.Millisecond))
	t.Logf("куча процесса: с подключёнными клиентами %s, пик %s (предел %s); стеки: %s → %s; пиковый RSS %s",
		mib(base.HeapInuse), mib(peak), mib(limit), mib(base.StackInuse), mib(peakStack.Load()), mib(peakRSS(t)))
	t.Logf("закрыто переполнением или уходом: %d из %d", closed.Load(), clients)

	assert.LessOrEqualf(t, peak, limit,
		"пик HeapInuse сценария обязан укладываться в N × max_buffer_bytes × 1,2 + 64 МиБ = %s, вышло %s",
		mib(limit), mib(peak))
}

// Эфемерное сообщение исключает хранение тела из замера кучи.
func loadPublication(t *testing.T, h *harness, body string) push.PublishRequest {
	t.Helper()
	req := h.publishRequest(t, fmt.Sprintf("%032x", 1), body)
	req.Batch.Requests[0].GetIncomingMessages().Messages[0].Expiry = 0
	return req
}

// getrusage отдаёт байты на darwin и килобайты на linux.
func peakRSS(t *testing.T) uint64 {
	t.Helper()
	var ru syscall.Rusage
	require.NoErrorf(t, syscall.Getrusage(syscall.RUSAGE_SELF, &ru), "getrusage")
	rss := uint64(ru.Maxrss)
	if runtime.GOOS != "darwin" {
		rss *= 1024
	}
	return rss
}
