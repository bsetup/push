//go:build harness

// Command buslag — задержка шины в кластере: подписчик WebSocket на инстансе
// издателя и подписчик того же канала на втором инстансе; издатели шлют на
// первый как можно быстрее. Печатает темп публикации, сколько сообщений
// получил каждый подписчик и задержку второго инстанса относительно первого
// по каждому сообщению; второй получил не всё — код выхода 1.
//
// Харнесс финальной проверки (Ф-В2, docs/plans/02-audit.md): на кандидате
// rc.3 отправитель в шину публиковал по конверту с ожиданием ответа, и при
// темпе выше 1/RTT задержка второго инстанса росла до секунд, а очередь шины
// переполнялась и теряла конверты при исправном Redis. Собирается с тегом
// harness (make build/harness), запускается против двух инстансов cluster:
//
//	go run -tags harness ./test/stress/buslag -pub http://127.0.0.1:P1 -sub http://127.0.0.1:P2 -pubs 8 -per 3000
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
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
)

type arrivals struct {
	mu sync.Mutex
	at map[string]time.Time
}

func listen(url string, a *arrivals, want int, done chan<- struct{}) {
	conn, resp, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		log.Fatalf("ws: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	conn.SetReadLimit(1 << 24)
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				log.Printf("ws %s: %v", url[:30], err)
				close(done)
				return
			}
			now := time.Now()
			fr, _ := protocol.DecodeLegacy(string(data))
			a.mu.Lock()
			for _, f := range fr {
				a.at[f.Text] = now
			}
			n := len(a.at)
			a.mu.Unlock()
			if n >= want {
				close(done)
				return
			}
		}
	}()
}

func main() {
	pub := flag.String("pub", "", "http://host:port инстанса издателя")
	sub := flag.String("sub", "", "http://host:port второго инстанса")
	key := flag.String("key", "dev-only-insecure-key-do-not-deploy", "")
	pubs := flag.Int("pubs", 8, "")
	per := flag.Int("per", 500, "")
	flag.Parse()
	ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	mac := hmac.New(sha1.New, []byte(*key))
	mac.Write([]byte(ch))
	cid := ch + "." + hex.EncodeToString(mac.Sum(nil))
	want := *pubs * *per
	a1 := &arrivals{at: map[string]time.Time{}}
	a2 := &arrivals{at: map[string]time.Time{}}
	d1, d2 := make(chan struct{}), make(chan struct{})
	listen("ws"+strings.TrimPrefix(*pub, "http")+"/bitrix/subws/?CHANNEL_ID="+cid, a1, want, d1)
	listen("ws"+strings.TrimPrefix(*sub, "http")+"/bitrix/subws/?CHANNEL_ID="+cid, a2, want, d2)
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	var wg sync.WaitGroup
	for p := range *pubs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
			for i := range *per {
				rq, _ := http.NewRequestWithContext(
					context.Background(),
					http.MethodPost,
					*pub+"/bitrix/pub/?CHANNEL_ID="+ch,
					strings.NewReader(fmt.Sprintf(`"p%d-%d"`, p, i)),
				)
				rq.Header.Set("Message-Expiry", "3600")
				res, err := c.Do(rq)
				if err != nil {
					log.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}
		}()
	}
	wg.Wait()
	pubDur := time.Since(start)
	timeout := time.After(60 * time.Second)
	select {
	case <-d1:
	case <-timeout:
	}
	select {
	case <-d2:
	case <-timeout:
	}
	a1.mu.Lock()
	a2.mu.Lock()
	var lags []time.Duration
	var last1, last2 time.Time
	for b, t1 := range a1.at {
		if t1.After(last1) {
			last1 = t1
		}
		if t2, ok := a2.at[b]; ok {
			lags = append(lags, t2.Sub(t1))
			if t2.After(last2) {
				last2 = t2
			}
		}
	}
	slices.Sort(lags)
	q := func(f float64) time.Duration {
		if len(lags) == 0 {
			return 0
		}
		return lags[int(f*float64(len(lags)-1))]
	}
	fmt.Printf("опубликовано %d за %s (%.0f/с); у инстанса издателя %d, у второго %d\n",
		want, pubDur.Round(time.Millisecond), float64(want)/pubDur.Seconds(), len(a1.at), len(a2.at))
	fmt.Printf(
		"задержка второго инстанса: p50 %s, p90 %s, max %s; последнее сообщение у второго позже на %s\n",
		q(0.5).Round(time.Millisecond),
		q(0.9).Round(time.Millisecond),
		q(1).Round(time.Millisecond),
		last2.Sub(last1).Round(time.Millisecond),
	)
	if len(a1.at) < want || len(a2.at) < want {
		os.Exit(1)
	}
}
