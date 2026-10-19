//go:build harness

// Command publish — пропускная способность POST /pub/: c параллельных
// издателей в течение d, каждый со своим соединением, по сотне каналов.
// Печатает публикаций в секунду.
//
// Это число принятых запросов, а не доставленных сообщений: ответ издателю
// уходит до исполнения публикации (ADR-0004), поэтому бенчмарки плана
// доработки (шаги 20, 21) меряют доставку подписчику, а этот харнесс служит
// грубым ориентиром нагрузки — так его и использовала перепроверка V1
// (docs/plans/02-audit.md). Собирается с тегом harness (make build/harness):
//
//	go run -tags harness ./test/bench/publish -base http://127.0.0.1:8080 -c 50 -d 5s
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	base := flag.String("base", "http://127.0.0.1:8080", "адрес слушателя с маршрутом pub")
	c := flag.Int("c", 50, "параллельных издателей")
	d := flag.Duration("d", 5*time.Second, "длительность прогона")
	flag.Parse()

	var n atomic.Int64
	deadline := time.Now().Add(*d)
	var wg sync.WaitGroup
	for g := range *c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
			for i := 0; time.Now().Before(deadline); i++ {
				ch := fmt.Sprintf("%032x", (g*7919+i)%100+1)
				req, err := http.NewRequest(http.MethodPost, *base+"/bitrix/pub/?CHANNEL_ID="+ch,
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
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	fmt.Printf("c=%d: %d публикаций за %s = %.0f/с\n", *c, n.Load(), *d, float64(n.Load())/d.Seconds())
}
