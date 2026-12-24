//go:build harness

// Command lp проверяет докачку при раздельном чтении ключей (ADR-0039).
package main

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"
)

type config struct {
	base     string
	key      string
	pubs     int
	per      int
	rounds   int
	jitter   int
	expiry   string
	clients  int
	ws       int
	channels int
	every    time.Duration
}

type tally struct {
	lost       int
	inversions int
}

func main() {
	var c config
	flag.StringVar(&c.base, "base", "http://127.0.0.1:8080", "адрес слушателя с маршрутами sub и pub")
	flag.StringVar(&c.key, "key", "dev-only-insecure-key-do-not-deploy", "ключ подписи арендатора (key в [[tenant]])")
	flag.IntVar(&c.pubs, "pubs", 4, "параллельных издателей")
	flag.IntVar(&c.per, "per", 25, "сообщений на издателя за раунд")
	flag.IntVar(&c.rounds, "rounds", 10, "раундов, каждый на своём канале")
	flag.IntVar(&c.jitter, "jitter", 5, "наибольшая пауза издателя между публикациями, мс")
	flag.StringVar(&c.expiry, "expiry", "3600", "значение заголовка Message-Expiry")
	flag.IntVar(&c.clients, "clients", 1, "клиентов long-polling на канале раунда")
	flag.IntVar(&c.ws, "ws", 0, "подписчиков WebSocket на канале раунда")
	flag.IntVar(
		&c.channels,
		"channels",
		1,
		"каналов раунда (1 или 2): клиенты подписаны на все, издатели публикуют по очереди",
	)
	flag.DurationVar(
		&c.every,
		"wsreconnect",
		0,
		"WebSocket переподключается с курсором через этот срок; 0 — не переподключается",
	)
	flag.Parse()
	if c.channels < 1 || c.channels > 2 {
		log.Fatalf("-channels — 1 или 2")
	}

	var lp, ws tally
	total := 0
	for r := range c.rounds {
		l, w := round(c, r)
		lp.lost += l.lost
		lp.inversions += l.inversions
		ws.lost += w.lost
		ws.inversions += w.inversions
		total += c.pubs * c.per
	}
	fmt.Printf("итого: опубликовано %d; long-polling (%d клиентов): потеряно %d, инверсий %d; "+
		"WebSocket (%d подписчиков): потеряно %d, инверсий %d\n",
		total, c.clients, lp.lost, lp.inversions, c.ws, ws.lost, ws.inversions)
	if lp.lost+lp.inversions+ws.lost+ws.inversions > 0 {
		os.Exit(1)
	}
}

func round(c config, r int) (lp, ws tally) {
	var chans, signed []string
	for range c.channels {
		ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
		mac := hmac.New(sha1.New, []byte(c.key))
		mac.Write([]byte(ch))
		chans = append(chans, ch)
		signed = append(signed, ch+"."+hex.EncodeToString(mac.Sum(nil)))
	}
	channelID := strings.Join(signed, "/")

	subscribers := make([]*wsClient, c.ws)
	for i := range subscribers {
		subscribers[i] = startWS(c.base, channelID, c.every)
	}

	pollers := make([]*poller, c.clients)
	for i := range pollers {
		pollers[i] = newPoller(c.base, channelID)
	}
	seed(c, chans[0], pollers)

	var mu sync.Mutex
	var lastPub time.Time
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

	var wg sync.WaitGroup
	for p := range c.pubs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pub := newPublisher(c, chans...)
			pub.next = p
			for i := range c.per {
				pub.post(fmt.Sprintf(`"p%d-%d"`, p, i))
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
	for _, s := range subscribers {
		s.stop()
	}
	clients.Wait()

	want := make([]string, 0, c.pubs*c.per)
	for p := range c.pubs {
		for i := range c.per {
			want = append(want, fmt.Sprintf(`"p%d-%d"`, p, i))
		}
	}
	for _, s := range subscribers {
		s.waitFor(want, 3*time.Second)
	}

	var report []string
	for i, p := range pollers {
		t := p.d.score(want)
		lp.lost += t.lost
		lp.inversions += t.inversions
		report = append(report, fmt.Sprintf("lp%d %d/%d", i, t.lost, t.inversions))
	}
	for i, s := range subscribers {
		t := s.d.score(want)
		ws.lost += t.lost
		ws.inversions += t.inversions
		report = append(report, fmt.Sprintf("ws%d %d/%d", i, t.lost, t.inversions))
		s.close()
	}
	fmt.Printf("раунд %d: опубликовано %d; потеряно/инверсий по клиентам: %s\n",
		r, len(want), strings.Join(report, ", "))
	return lp, ws
}

// seed даёт long-polling клиентам начальный курсор.
func seed(c config, ch string, pollers []*poller) {
	var wg sync.WaitGroup
	for _, p := range pollers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.first()
		}()
	}
	time.Sleep(150 * time.Millisecond) // клиентам — время встать в реестр
	newPublisher(c, ch).post(`"seed"`)
	wg.Wait()
	for i, p := range pollers {
		if p.cursor == "" {
			log.Fatalf("опорное сообщение не пришло клиенту %d", i)
		}
	}
}

type delivered struct {
	mu       sync.Mutex
	bodies   map[string]bool
	max      string
	inverted int
}

func (d *delivered) add(mid, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bodies == nil {
		d.bodies = map[string]bool{}
	}
	d.bodies[body] = true
	if mid < d.max {
		d.inverted++
	}
	if mid > d.max {
		d.max = mid
	}
}

func (d *delivered) has(body string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bodies[body]
}

func (d *delivered) score(want []string) tally {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := tally{inversions: d.inverted}
	for _, b := range want {
		if !d.bodies[b] {
			t.lost++
		}
	}
	return t
}
