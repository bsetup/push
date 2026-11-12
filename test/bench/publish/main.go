//go:build harness

// Command publish — пропускная способность публикации, измеренная доставкой:
// c параллельных издателей POST /pub/ в течение d, каждый со своим
// соединением, по сотне каналов; на каждом канале — подписчик WebSocket.
// Печатает и принятые публикации в секунду, и доставленные подписчикам.
//
// Метрика планов доработки (шаги 20, 21) — доставленные: ответ издателю
// уходит до исполнения публикации (ADR-0004), и число принятых запросов
// ничего не говорит о том, сколько сообщений дошло. Доставленные считаются от
// старта издателей до последней доставки, а ждут их, пока не придут все
// принятые или не наступит трёхсекундная тишина. Собирается с тегом harness
// (make build/harness):
//
//	go run -tags harness ./test/bench/publish -base http://127.0.0.1:8080 -c 50 -d 10s
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
)

const channels = 100

// counter — доставки подписчикам и момент последней.
type counter struct {
	n    atomic.Int64
	mu   sync.Mutex
	last time.Time
}

func (c *counter) add(n int) {
	c.n.Add(int64(n))
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
}

func (c *counter) lastAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

func main() {
	base := flag.String("base", "http://127.0.0.1:8080", "адрес слушателя с маршрутами sub и pub")
	key := flag.String("key", "dev-only-insecure-key-do-not-deploy", "ключ подписи (security.key)")
	c := flag.Int("c", 50, "параллельных издателей")
	d := flag.Duration("d", 10*time.Second, "длительность публикации")
	flag.Parse()

	var got counter
	subs := make([]*websocket.Conn, 0, channels)
	for i := range channels {
		subs = append(subs, subscribe(*base, *key, channelOf(i), &got))
	}
	time.Sleep(300 * time.Millisecond) // подписчикам — время встать в реестр

	var accepted atomic.Int64
	start := time.Now()
	deadline := start.Add(*d)
	var wg sync.WaitGroup
	for g := range *c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
			for i := 0; time.Now().Before(deadline); i++ {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
					*base+"/bitrix/pub/?CHANNEL_ID="+channelOf((g*7919+i)%channels),
					strings.NewReader(`{"module_id":"x","command":"y","params":{}}`))
				if err != nil {
					log.Fatalf("запрос публикации: %v", err)
				}
				req.Header.Set("Message-Expiry", "3600")
				res, err := cl.Do(req)
				if err != nil {
					log.Fatalf("публикация: %v", err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	published := time.Since(start)

	for quiet := time.Now(); got.n.Load() < accepted.Load() && time.Since(quiet) < 3*time.Second; {
		before := got.n.Load()
		time.Sleep(50 * time.Millisecond)
		if got.n.Load() != before {
			quiet = time.Now()
		}
	}
	elapsed := got.lastAt().Sub(start)
	for _, s := range subs {
		_ = s.Close(websocket.StatusNormalClosure, "")
	}

	fmt.Printf("c=%d: принято %d за %s = %.0f/с; доставлено подписчикам %d за %s = %.0f/с\n",
		*c, accepted.Load(), published.Round(time.Millisecond), float64(accepted.Load())/published.Seconds(),
		got.n.Load(), elapsed.Round(time.Millisecond), float64(got.n.Load())/elapsed.Seconds())
}

// channelOf — приватный канал номер i.
func channelOf(i int) string { return fmt.Sprintf("%032x", i+1) }

// subscribe подключает подписчика WebSocket к каналу и считает его доставки.
func subscribe(base, key, ch string, got *counter) *websocket.Conn {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(ch))
	url := "ws" + strings.TrimPrefix(base, "http") + "/bitrix/subws/?CHANNEL_ID=" + ch + "." +
		hex.EncodeToString(mac.Sum(nil))
	conn, resp, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		log.Fatalf("подключение WebSocket: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	conn.SetReadLimit(1 << 24)
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			frames, err := protocol.DecodeLegacy(string(data))
			if err != nil {
				log.Fatalf("кадр не разбирается: %v", err)
			}
			got.add(len(frames))
		}
	}()
	return conn
}
