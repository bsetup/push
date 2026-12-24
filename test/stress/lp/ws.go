//go:build harness

package main

import (
	"context"
	"log"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
)

// wsClient — подписчик WebSocket. Без переподключения всё опубликованное
// после его подключения обязано прийти живьём. С переподключением
// (-wsreconnect) он рвёт соединение в случайный момент (от половины до полутора
// every) и подключается снова с курсором, равным mid последнего полученного
// события, как session.mid у pull.js; пропущенное между соединениями обязано
// прийти докачкой. Докачка отдаёт самые свежие сообщения, не больше 100 на
// канал и 200 всего (контракт Store.Since, FR-30). Темп издателей
// (-jitter) обязан держать накопленное за жизнь соединения ниже предела: старшее
// срезает сам протокол, у оригинала так же.
type wsClient struct {
	url   string
	every time.Duration
	d     delivered

	mu      sync.Mutex
	conn    *websocket.Conn
	cursor  string
	stopped bool

	done chan struct{}
	last chan struct{}
}

// startWS подключает подписчика синхронно — до опорного сообщения он обязан
// стоять в реестре — и запускает чтение.
func startWS(base, channelID string, every time.Duration) *wsClient {
	c := &wsClient{
		url:   "ws" + strings.TrimPrefix(base, "http") + "/bitrix/subws/?CHANNEL_ID=" + channelID,
		every: every,
		done:  make(chan struct{}),
		last:  make(chan struct{}, 1),
	}
	conn := c.dial()
	go c.loop(conn)
	return c
}

func (c *wsClient) dial() *websocket.Conn {
	c.mu.Lock()
	url := c.url
	if c.cursor != "" {
		url += "&mid=" + c.cursor
	}
	c.mu.Unlock()
	conn, resp, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		log.Fatalf("подключение WebSocket: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	conn.SetReadLimit(1 << 24)
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	return conn
}

// loop читает соединение, а с переподключением — рвёт его по сроку и
// подключается снова с курсором. После stop соединение больше не рвётся.
func (c *wsClient) loop(conn *websocket.Conn) {
	defer close(c.done)
	for {
		if !c.read(conn) {
			return
		}
		_ = conn.CloseNow()
		conn = c.dial()
	}
}

// read читает одно соединение; true — срок соединения вышел, пора
// переподключаться.
func (c *wsClient) read(conn *websocket.Conn) bool {
	// Срок соединения случаен, от половины до полутора every: обрыв приходится
	// и на середину окна коалесцирования процесса (transport.defaultBatchWindow,
	// site/content/docs/compatibility/websocket.md §8.2), когда накопленное ещё не отправлено и
	// вернётся только докачкой.
	life := c.every/2 + time.Duration(rand.Int64N(int64(c.every)+1)) //nolint:gosec // G404: момент обрыва, не секрет
	deadline := time.Now().Add(life)
	for {
		ctx, cancel := context.Background(), context.CancelFunc(func() {})
		reconnecting := c.every > 0 && !c.isStopped()
		if reconnecting {
			ctx, cancel = context.WithDeadline(context.Background(), deadline)
		}
		_, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			return reconnecting && !time.Now().Before(deadline)
		}
		frames, err := protocol.DecodeLegacy(string(data))
		if err != nil {
			log.Printf("кадр не разбирается: %v", err)
			return false
		}
		for _, f := range frames {
			c.d.add(f.MID.String(), f.Text)
			c.mu.Lock()
			c.cursor = f.MID.String()
			c.mu.Unlock()
		}
		select {
		case c.last <- struct{}{}:
		default:
		}
	}
}

func (c *wsClient) isStopped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

// stop прекращает переподключения: дальше — одно соединение до конца раунда.
func (c *wsClient) stop() {
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
}

// close закрывает текущее соединение и прекращает переподключения.
func (c *wsClient) close() {
	c.stop()
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

// waitFor ждёт, пока придёт всё опубликованное или наступит тишина quiet.
func (c *wsClient) waitFor(want []string, quiet time.Duration) {
	for {
		missing := false
		for _, b := range want {
			if !c.d.has(b) {
				missing = true
				break
			}
		}
		if !missing {
			return
		}
		select {
		case <-c.last:
		case <-c.done:
			return
		case <-time.After(quiet):
			return
		}
	}
}
