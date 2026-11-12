//go:build harness

// Command xkey — стресс доставки батчем PHP-формы: издатель кладёт в один
// RequestBatch K сообщений в канал A и следом одно в канал B (события хита в
// личный и общий канал пользователя), а клиенты long-polling по правилу
// pull.js и подписчики WebSocket подписаны на A/B. Итог по каждому клиенту —
// потери, повторы и инверсии mid; ненулевой — код выхода 1.
//
// Харнесс финальной проверки (Ф-К1, docs/plans/02-audit.md): партия
// конвейера видна в истории раньше, чем разослана, а sqlite и sqldb читают
// ключи подписки отдельными запросами — на кандидате rc.3 sqlite терял
// 18–54 сообщения из 51 200 доставок, батчами по 20 — целыми батчами.
// Харнесс test/stress/lp этого не ловит: он публикует по одному сообщению в
// запросе. С -pubbase издатели идут на другой инстанс: так меряется кластер
// (подписчики на одном инстансе, публикации — на другом, шина между ними).
// Собирается с тегом harness (make build/harness):
//
//	go run -tags harness ./test/stress/xkey -base http://127.0.0.1:8080 \
//	    -lp 8 -ws 2 -pubs 8 -batches 400 -k 1 -gap 1ms
package main

import (
	"bytes"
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
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

type config struct {
	base, pubbase, key string
	lp, ws, fan        int
	pubs, batches, k   int
	gap                time.Duration
	expiry             uint
}

func main() {
	var c config
	flag.StringVar(
		&c.base,
		"base",
		"http://127.0.0.1:8080",
		"адрес слушателя с маршрутом sub (и pub, если -pubbase не задан)",
	)
	flag.StringVar(
		&c.pubbase,
		"pubbase",
		"",
		"адрес издателей (по умолчанию -base): кластер — подписчики на одном инстансе, издатели на другом",
	)
	flag.StringVar(&c.key, "key", "dev-only-insecure-key-do-not-deploy", "ключ подписи (security.key)")
	flag.IntVar(&c.lp, "lp", 8, "клиентов long-polling на A/B")
	flag.IntVar(&c.ws, "ws", 2, "подписчиков WebSocket на A/B")
	flag.IntVar(&c.fan, "fan", 0, "немых подписчиков WebSocket только на A (замедляют рассылку)")
	flag.IntVar(&c.pubs, "pubs", 4, "издателей")
	flag.IntVar(&c.batches, "batches", 200, "батчей на издателя")
	flag.IntVar(&c.k, "k", 1, "сообщений в A на батч (затем одно в B); 0 — только B")
	flag.DurationVar(&c.gap, "gap", 0, "пауза издателя между батчами")
	flag.UintVar(&c.expiry, "expiry", 3600, "expiry сообщений")
	flag.Parse()
	if c.pubbase == "" {
		c.pubbase = c.base
	}
	if !run(c) {
		os.Exit(1)
	}
}

// run — один прогон: подписчики встают, опорное сообщение даёт курсор
// клиентам long-polling, издатели шлют батчи, клиенты опрашивают до
// полуторасекундной тишины после конца публикаций.
func run(c config) bool {
	a := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	b := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	ab := sign(c.key, a) + "/" + sign(c.key, b)

	var fans []*wsClient
	for range c.fan {
		fans = append(fans, startWS(c.base, sign(c.key, a), false))
	}
	var wss []*wsClient
	for range c.ws {
		wss = append(wss, startWS(c.base, ab, true))
	}
	pollers := make([]*poller, c.lp)
	for i := range pollers {
		pollers[i] = newPoller(c.base + "/bitrix/sub/?CHANNEL_ID=" + ab)
	}
	pub := newPublisher(c.pubbase)
	seed(pub, a, pollers)

	var mu sync.Mutex
	lastPub := time.Now()
	published := make(chan struct{})
	var clients sync.WaitGroup
	for _, p := range pollers {
		clients.Add(1)
		go func() {
			defer clients.Done()
			p.run(published, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return time.Since(lastPub) > 1500*time.Millisecond
			})
		}()
	}

	aid, _ := hex.DecodeString(a)
	bid, _ := hex.DecodeString(b)
	var pw sync.WaitGroup
	for pi := range c.pubs {
		pw.Add(1)
		go func() {
			defer pw.Done()
			for i := range c.batches {
				pub.batch(batchOf(c, pi, i, aid, bid))
				mu.Lock()
				lastPub = time.Now()
				mu.Unlock()
				if c.gap > 0 {
					time.Sleep(c.gap)
				}
			}
		}()
	}
	pw.Wait()
	close(published)
	clients.Wait()

	want := wanted(c)
	for _, w := range wss {
		w.waitFor(want, 5*time.Second)
	}
	ok := report(c, want, pollers, wss)
	for _, f := range fans {
		f.close()
	}
	return ok
}

// batchOf — батч издателя pi номер i: K сообщений в A, затем одно в B.
func batchOf(c config, pi, i int, aid, bid []byte) []byte {
	msgs := make([]*pb.IncomingMessage, 0, c.k+1)
	for j := range c.k {
		msgs = append(msgs, &pb.IncomingMessage{
			Receivers: []*pb.Receiver{{IsPrivate: true, Id: aid}},
			Expiry:    uint32(c.expiry), //nolint:gosec // G115: expiry из флага
			Body:      fmt.Sprintf(`"p%d-%d-a%d"`, pi, i, j),
			Type:      "x",
		})
	}
	msgs = append(msgs, &pb.IncomingMessage{
		Receivers: []*pb.Receiver{{IsPrivate: true, Id: bid}},
		Expiry:    uint32(c.expiry), //nolint:gosec // G115: expiry из флага
		Body:      fmt.Sprintf(`"p%d-%d-b"`, pi, i),
		Type:      "x",
	})
	raw, err := proto.Marshal(&pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs}}}}})
	if err != nil {
		log.Fatalf("батч: %v", err)
	}
	return raw
}

// wanted — тела всех опубликованных сообщений.
func wanted(c config) []string {
	var want []string
	for pi := range c.pubs {
		for i := range c.batches {
			for j := range c.k {
				want = append(want, fmt.Sprintf(`"p%d-%d-a%d"`, pi, i, j))
			}
			want = append(want, fmt.Sprintf(`"p%d-%d-b"`, pi, i))
		}
	}
	return want
}

// seed — опорное сообщение: клиенты long-polling подписаны без курсора и
// получают его живьём, его mid и становится их курсором.
func seed(pub *publisher, ch string, pollers []*poller) {
	var wg sync.WaitGroup
	for _, p := range pollers {
		wg.Add(1)
		go func() { defer wg.Done(); p.take(p.poll()) }()
	}
	time.Sleep(200 * time.Millisecond) // клиентам — время встать в реестр
	pub.text(ch, `"seed"`)
	wg.Wait()
	for i, p := range pollers {
		if p.cursor == "" {
			log.Fatalf("опорное сообщение не пришло клиенту %d", i)
		}
	}
}

// publisher — издатели PHP: POST /pub/ на доверенном маршруте.
type publisher struct {
	base   string
	client *http.Client
}

func newPublisher(base string) *publisher {
	return &publisher{base: base, client: &http.Client{Timeout: 30 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 64}}}
}

func (p *publisher) batch(raw []byte) {
	p.post(p.base+"/bitrix/pub/?binaryMode=true", raw, nil)
}

func (p *publisher) text(ch, body string) {
	p.post(p.base+"/bitrix/pub/?CHANNEL_ID="+ch, []byte(body), map[string]string{"Message-Expiry": "3600"})
}

func (p *publisher) post(url string, body []byte, hdr map[string]string) {
	rq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	for k, v := range hdr {
		rq.Header.Set(k, v)
	}
	res, err := p.client.Do(rq)
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		log.Fatalf("публикация: статус %d", res.StatusCode)
	}
}

func sign(key, ch string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(ch))
	return ch + "." + hex.EncodeToString(mac.Sum(nil))
}

// report печатает итог по каждому клиенту и говорит, чист ли прогон.
//
// Плохой прогон — потеря класса «гонка», инверсия или повтор у кого угодно и
// любая потеря у подписчика WebSocket. Потери long-polling на пределе
// докачки (FR-30: 100 событий канала и 200 всего на ответ) — свойство
// протокола, а не дефект: они печатаются отдельно и код выхода не портят.
func report(c config, want []string, pollers []*poller, wss []*wsClient) bool {
	mids := knownMids(pollers, wss)
	bad, races, limits := 0, 0, 0
	var rep []string
	for i, p := range pollers {
		s := p.d.score(want)
		race, fr30 := classify(p, want, mids)
		bad += race + s.inverted + s.dups
		races += race
		limits += fr30
		rep = append(rep, fmt.Sprintf("lp%d lost=%d (гонка %d, предел FR-30 %d) inv=%d dup=%d maxresp=%d %v",
			i, s.lost, race, fr30, s.inverted, s.dups, p.d.maxResp, s.missing))
		if len(s.missing) > 0 {
			rep = append(rep, explain(p, s.missing[0]))
		}
	}
	for i, w := range wss {
		s := w.d.score(want)
		bad += s.lost + s.inverted + s.dups
		races += s.lost
		rep = append(rep, fmt.Sprintf("ws%d lost=%d inv=%d dup=%d %v", i, s.lost, s.inverted, s.dups, s.missing))
		w.close()
	}
	fmt.Printf("опубликовано %d (A %d, B %d)\n%s\nпотерь класса «гонка» %d, на пределе докачки FR-30 %d\n",
		len(want), c.pubs*c.batches*c.k, c.pubs*c.batches, strings.Join(rep, "\n"), races, limits)
	return bad == 0
}
