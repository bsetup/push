//go:build harness

// Command lp — стресс доставки long-polling на живом процессе: клиент по
// правилу pull.js (курсор — mid последнего события ответа, на 304 —
// Last-Message-Id) против нескольких параллельных издателей POST /pub/, как
// воркеры PHP. Итог — сколько опубликованных с expiry > 0 сообщений до
// клиента не дошло; ненулевой итог — код выхода 1.
//
// Харнесс аудита (перепроверка V1, находки П4-01 и П4-02,
// docs/plans/02-audit.md): на коде до шага 20 он терял 6–13 % сообщений.
// Собирается с тегом harness (make build/harness), запускается против
// процесса, поднятого make run:
//
//	go run -tags harness ./test/stress/lp -base http://127.0.0.1:8080
package main

import (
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
	"strings"
	"sync"
	"time"

	"bsetup-push/internal/protocol"
)

// answer — ответ одного опроса: с каким курсором спрашивали и что пришло.
type answer struct {
	cursor string
	status int
	mids   []string
	bodies []string
}

type config struct {
	base   string
	key    string
	pubs   int
	per    int
	rounds int
	jitter int
	expiry string
}

func main() {
	var c config
	flag.StringVar(&c.base, "base", "http://127.0.0.1:8080", "адрес слушателя с маршрутами sub и pub")
	flag.StringVar(&c.key, "key", "dev-only-insecure-key-do-not-deploy", "ключ подписи (security.key)")
	flag.IntVar(&c.pubs, "pubs", 4, "параллельных издателей")
	flag.IntVar(&c.per, "per", 25, "сообщений на издателя за раунд")
	flag.IntVar(&c.rounds, "rounds", 10, "раундов, каждый на своём канале")
	flag.IntVar(&c.jitter, "jitter", 5, "наибольшая пауза издателя между публикациями, мс")
	flag.StringVar(&c.expiry, "expiry", "3600", "значение заголовка Message-Expiry")
	flag.Parse()

	lost, total := 0, 0
	for r := range c.rounds {
		l := round(c, r)
		lost += l
		total += c.pubs * c.per
	}
	fmt.Printf("итого: потеряно %d из %d (%.1f%%)\n", lost, total, 100*float64(lost)/float64(total))
	if lost > 0 {
		os.Exit(1)
	}
}

// round — один канал: опорное сообщение даёт курсор, издатели публикуют,
// клиент опрашивает до полуторасекундной тишины после конца публикаций.
func round(c config, r int) int {
	ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	mac := hmac.New(sha1.New, []byte(c.key))
	mac.Write([]byte(ch))
	channelID := ch + "." + hex.EncodeToString(mac.Sum(nil))

	pollClient := &http.Client{Timeout: 60 * time.Second}
	post := func(cl *http.Client, body string) {
		req, err := http.NewRequest(http.MethodPost, c.base+"/bitrix/pub/?CHANNEL_ID="+ch, strings.NewReader(body))
		if err != nil {
			log.Fatalf("запрос публикации: %v", err)
		}
		req.Header.Set("Message-Expiry", c.expiry)
		res, err := cl.Do(req)
		if err != nil {
			log.Fatalf("публикация: %v", err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	poll := func(cursor string) answer {
		u := c.base + "/bitrix/sub/?CHANNEL_ID=" + channelID
		if cursor != "" {
			u += "&mid=" + cursor
		}
		res, err := pollClient.Get(u)
		if err != nil {
			log.Fatalf("опрос: %v", err)
		}
		raw, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			log.Fatalf("тело опроса: %v", err)
		}
		out := answer{cursor: cursor, status: res.StatusCode}
		switch res.StatusCode {
		case http.StatusOK:
			frames, err := protocol.DecodeLegacy(string(raw))
			if err != nil {
				log.Fatalf("ответ опроса не разбирается: %v", err)
			}
			for _, f := range frames {
				out.mids = append(out.mids, f.MID.String())
				out.bodies = append(out.bodies, f.Text)
			}
		case http.StatusNotModified:
			out.mids = []string{res.Header.Get("Last-Message-Id")}
		default:
			log.Fatalf("опрос: статус %d: %s", res.StatusCode, raw)
		}
		return out
	}

	publishers := make([]*http.Client, c.pubs+1)
	for i := range publishers {
		publishers[i] = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	}

	// Опорное сообщение: клиент подписан без курсора и получает его живьём.
	seedDone := make(chan answer, 1)
	go func() { seedDone <- poll("") }()
	time.Sleep(150 * time.Millisecond) // клиенту — время встать в реестр
	post(publishers[c.pubs], `"seed"`)
	seed := <-seedDone
	if seed.status != http.StatusOK || len(seed.mids) == 0 {
		log.Fatalf("опорное сообщение не пришло: статус %d", seed.status)
	}
	cursor := seed.mids[len(seed.mids)-1]

	received := map[string]bool{}
	var mu sync.Mutex
	var lastPub time.Time
	published := make(chan struct{})
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		for {
			select {
			case <-published:
				mu.Lock()
				quiet := time.Since(lastPub) > 1500*time.Millisecond
				mu.Unlock()
				if quiet {
					return
				}
			default:
			}
			got := make(chan answer, 1)
			go func(cur string) { got <- poll(cur) }(cursor)
			var a answer
			select {
			case a = <-got:
			case <-published:
				// После конца публикаций сорок секунд 304 ждать незачем.
				select {
				case a = <-got:
				case <-time.After(2 * time.Second):
					return
				}
			}
			switch {
			case a.status == http.StatusOK:
				for _, b := range a.bodies {
					received[b] = true
				}
				cursor = a.mids[len(a.mids)-1]
			case a.status == http.StatusNotModified && a.mids[0] != "":
				cursor = a.mids[0]
			}
		}
	}()

	var wg sync.WaitGroup
	for p := range c.pubs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range c.per {
				post(publishers[p], fmt.Sprintf(`"p%d-%d"`, p, i))
				mu.Lock()
				lastPub = time.Now()
				mu.Unlock()
				if c.jitter > 0 {
					time.Sleep(time.Duration(rand.IntN(c.jitter)) * time.Millisecond) //nolint:gosec // G404: темп издателя, не секрет
				}
			}
		}()
	}
	wg.Wait()
	close(published)
	<-clientDone

	lost := 0
	for p := range c.pubs {
		for i := range c.per {
			if !received[fmt.Sprintf(`"p%d-%d"`, p, i)] {
				lost++
			}
		}
	}
	fmt.Printf("раунд %d: потеряно %d из %d\n", r, lost, c.pubs*c.per)
	return lost
}
