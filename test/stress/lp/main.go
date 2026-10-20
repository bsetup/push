//go:build harness

// Command lp — стресс доставки на живом процессе: клиенты long-polling по
// правилу pull.js (курсор — mid последнего события ответа, на 304 —
// Last-Message-Id) и подписчики WebSocket на одном канале против нескольких
// параллельных издателей POST /pub/, как воркеры PHP. Итог по каждому
// клиенту — сколько опубликованных с expiry > 0 сообщений до него не дошло и
// сколько раз он получил mid меньше уже полученного (инверсия). Ненулевой
// итог — код выхода 1.
//
// Харнесс аудита (перепроверка V1, находки П4-01 и П4-02,
// docs/plans/02-audit.md): на коде до шага 20 он терял 6–13 % сообщений.
// Критерий шага 20 — N клиентов long-polling, M подписчиков WebSocket,
// восемь издателей и не меньше тысячи сообщений. Собирается с тегом harness
// (make build/harness), запускается против процесса, поднятого make run:
//
//	go run -tags harness ./test/stress/lp -base http://127.0.0.1:8080 \
//	    -clients 4 -ws 4 -pubs 8 -per 125 -rounds 1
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
	base    string
	key     string
	pubs    int
	per     int
	rounds  int
	jitter  int
	expiry  string
	clients int
	ws      int
}

// tally — итог одного клиента: сколько опубликованного не дошло и сколько
// раз mid пошёл назад.
type tally struct {
	lost       int
	inversions int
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
	flag.IntVar(&c.clients, "clients", 1, "клиентов long-polling на канале раунда")
	flag.IntVar(&c.ws, "ws", 0, "подписчиков WebSocket на канале раунда")
	flag.Parse()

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

// round — один канал: подписчики WebSocket встают первыми, опорное сообщение
// даёт курсор клиентам long-polling, издатели публикуют, клиенты опрашивают
// до полуторасекундной тишины после конца публикаций.
func round(c config, r int) (lp, ws tally) {
	ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	mac := hmac.New(sha1.New, []byte(c.key))
	mac.Write([]byte(ch))
	channelID := ch + "." + hex.EncodeToString(mac.Sum(nil))

	subscribers := make([]*wsClient, c.ws)
	for i := range subscribers {
		subscribers[i] = dialWS(c.base, channelID)
	}

	pollers := make([]*poller, c.clients)
	for i := range pollers {
		pollers[i] = newPoller(c.base, channelID)
	}
	seed(c, ch, pollers)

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
			pub := newPublisher(c, ch)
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

// seed — опорное сообщение: клиенты long-polling подписаны без курсора и
// получают его живьём, его mid и становится их курсором.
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

// delivered — что увидел клиент: тела по разу и mid в порядке доставки.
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
