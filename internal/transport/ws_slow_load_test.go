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

// Медленные клиенты не раздувают память процесса (П7-03, NFR-26; критерий
// шага 23): N клиентов, которые читают, но медленно, держат не больше
// N × max_buffer_bytes × 1,2 + 64 МиБ кучи. До шага 23 буфер писателя был
// ограничен шестьюдесятью четырьмя местами, а не байтами, окно коалесцирования
// копило без предела, и кадр окна собирался на каждого подписчика: тысяча
// медленных клиентов съедала 1,5–2,4 ГиБ.
//
//	make test/load                                    — 1000 клиентов, буфер 128 КиБ
//	BSPUSH_LOAD_SLOW=2000 BSPUSH_LOAD_BUFFER=262144 make test/load
//
// Транспорт — net.Pipe: запись в него ждёт чтения, поэтому «медленный клиент»
// здесь буквально медленный, без буферов ядра между ним и писателем. Куча
// меряется у процесса целиком, поэтому сценарий идёт своим запуском go test:
// остаток десяти тысяч соединений соседнего случая исказил бы замер.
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
		// Всплеск — одним батчем: так он целиком попадает в окно
		// коалесцирования, как у портала, публикующего пачку событий хита.
		o.Limits.MaxMessagesPerRequest = messages
	})
	ln := newPipeListener()
	serveLoad(t, h.handler, ln)

	// Все клиенты — на одном канале: рассылка у них общая, и сообщение в
	// памяти одно, — значит, всё, что сверх него, — цена соединений.
	//
	// Клиент читает быстро, пока не получит первое сообщение, и медленно
	// после: первое уходит сразу и открывает окно коалесцирования, и
	// всплеск, пришедший в окно, писатель копит, а не пишет. Так и выглядит
	// худший случай аудита: на исходе окна каждое соединение собирало кадр
	// из всего всплеска (П7-02, П7-06), а запись его в медленного клиента
	// держала кадр в памяти до срока записи (П7-03).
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
	list := burst.Batch.Requests[0].GetIncomingMessages()
	for range messages - 1 {
		list.Messages = append(list.Messages, &pb.IncomingMessage{Receivers: list.Messages[0].GetReceivers(), Body: payload})
	}
	_, err = h.core.Publish(t.Context(), burst)
	require.NoErrorf(t, err, "всплеск обязан публиковаться")
	// Медленный клиент за это время либо дочитывает, либо закрывается
	// переполнением; срок — с запасом на тысячу соединений.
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

// loadPublication — доверенная публикация эфемерного сообщения в канал
// сценария: хранилищу в памяти держать его незачем, и в куче остаётся только
// цена рассылки.
func loadPublication(t *testing.T, h *harness, body string) push.PublishRequest {
	t.Helper()
	req := h.publishRequest(t, fmt.Sprintf("%032x", 1), body)
	req.Batch.Requests[0].GetIncomingMessages().Messages[0].Expiry = 0
	return req
}

// peakRSS — пиковая резидентная память процесса: у ОС, а не у рантайма.
// getrusage отдаёт её в байтах на darwin и в килобайтах на linux.
func peakRSS(t *testing.T) uint64 {
	t.Helper()
	var ru syscall.Rusage
	require.NoErrorf(t, syscall.Getrusage(syscall.RUSAGE_SELF, &ru), "getrusage")
	rss := uint64(ru.Maxrss) //nolint:gosec // G115: размер памяти неотрицателен
	if runtime.GOOS != "darwin" {
		rss *= 1024
	}
	return rss
}
