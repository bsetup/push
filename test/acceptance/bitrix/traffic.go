//go:build harness

package main

import (
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"sync"
	"time"
)

type trafficOptions struct {
	perKind    int
	rate       float64
	publishers int
	ready      string
	stop       string
	window     string
	reload     string
	limit      time.Duration
	settle     time.Duration
	restarts   int
}

// runTraffic — клиенты всех видов под непрерывными хитами PHP, пока не
// появится файл stop; затем ожидание доставки и итог.
func runTraffic(o options, t trafficOptions) int {
	shared := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: общий канал прогона, не секрет
	stop := make(chan struct{})
	reloadWin := watchWindow(t.reload, stop)
	var clients []*client
	for _, ws := range []bool{false, true} {
		for _, binary := range []bool{false, true} {
			for _, base := range o.subscriberBases() {
				for range t.perKind {
					priv := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: канал клиента, не секрет
					clients = append(clients, &client{
						name: kindName(ws, binary, base, o), ws: ws, binary: binary, base: base,
						channel: o.signed(priv) + "/" + o.signed(shared), o: o,
						log: newClientLog(), http: httpClient(), reloadWin: reloadWin, stopped: make(chan struct{}),
					})
				}
			}
		}
	}
	privOf := func(c *client) string { return c.channel[:32] }
	for _, c := range clients {
		go c.run(stop)
	}

	l := newLedger(watchWindow(t.window, stop))
	pub := newPHP(o)
	// Опорное событие в общий канал: пока его не увидели все, подписки нет.
	// В учёт оно не идёт: клиент, вставший в реестр позже, его и не ждёт.
	for attempt := 0; ; attempt++ {
		seed := newEvent([]string{shared}, fmt.Sprintf("seed-%d", attempt), 0)
		_, _, _ = pub.sendProtobuf([]event{seed})
		if waitAll(clients, seed.id, 5*time.Second) {
			break
		}
		if attempt == 11 {
			log.Printf("опорное событие не дошло до всех клиентов за минуту")
			close(stop)
			return report(clients, l, t, reloadWin)
		}
	}
	if err := os.WriteFile(t.ready, []byte("ready\n"), 0o644); err != nil { //nolint:gosec // G306: файл-сигнал стенда
		log.Fatalf("файл готовности: %v", err)
	}
	log.Printf("клиентов %d подписаны, издатели начинают", len(clients))

	deadline := time.Now().Add(t.limit)
	var wg sync.WaitGroup
	for p := range t.publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			php := newPHP(o)
			every := time.Duration(float64(t.publishers) / t.rate * float64(time.Second))
			for n := 0; ; n++ {
				if _, err := os.Stat(t.stop); err == nil || time.Now().After(deadline) {
					return
				}
				hit(php, l, clients, privOf, shared, fmt.Sprintf("p%d-%d", p, n), o.expiry)
				time.Sleep(every/2 + time.Duration(rand.Int64N(int64(every)))) //nolint:gosec // G404: темп издателя
			}
		}()
	}
	wg.Wait()
	l.mu.Lock()
	log.Printf(
		"издатели остановлены: принято событий %d, POST %d; ждём доставки до %s",
		len(l.published),
		l.posts,
		t.settle,
	)
	l.mu.Unlock()
	settle(clients, l, t.settle)
	close(stop)
	for _, c := range clients {
		select {
		case <-c.stopped:
		case <-time.After(10 * time.Second):
		}
	}
	return report(clients, l, t, reloadWin)
}

// hit — один хит портала одной из форм: [100+50] и [60+60] одним Request,
// текстовый путь по nginx_command_per_hit, событие общего канала. Получатели —
// клиенты стенда вперемешку с офлайн-каналами до нужного числа.
func hit(p *php, l *ledger, clients []*client, privOf func(*client) string, shared, id string, expiry uint32) {
	pick := func(n int, idx []int) ([]string, map[string]int) {
		owner := map[string]int{}
		var chans []string
		for _, i := range idx {
			ch := privOf(clients[i])
			owner[ch] = i
			chans = append(chans, ch)
		}
		for len(chans) < n {
			chans = append(chans, fmt.Sprintf("%032x", rand.Uint64())) //nolint:gosec // G404: офлайн-получатель
		}
		rand.Shuffle( //nolint:gosec // G404: порядок получателей, не секрет
			len(chans),
			func(i, j int) { chans[i], chans[j] = chans[j], chans[i] },
		)
		return chans, owner
	}
	all := rand.Perm(len(clients)) //nolint:gosec // G404: разбиение клиентов, не секрет
	half := all[:len(all)/2]
	other := all[len(all)/2:]

	switch rand.IntN(4) { //nolint:gosec // G404: форма хита
	case 0: // одно событие на 150 получателей → [100+50] в одном Request
		chans, owner := pick(150, all)
		protobuf(p, l, "protobuf [100+50]", []event{newEvent(chans, id, expiry)}, owner)
	case 1: // два события по 60 → [60+60] в одном Request
		a, ownA := pick(60, half)
		b, ownB := pick(60, other)
		for k, v := range ownB {
			ownA[k] = v
		}
		protobuf(p, l, "protobuf [60+60]", []event{newEvent(a, id+"a", expiry), newEvent(b, id+"b", expiry)}, ownA)
	case 2: // текстовый путь: 150 каналов → два POST по nginx_command_per_hit
		chans, owner := pick(150, all)
		e := newEvent(chans, id, expiry)
		groups, accepted := p.sendText(e)
		for g, chs := range groups {
			l.post("текст", accepted[g])
			if accepted[g].ok() {
				l.accept(id, recipients(chs, owner))
			}
		}
	default: // событие общего канала — всем клиентам
		owner := map[string]int{}
		protobuf(p, l, "protobuf общий", []event{newEvent([]string{shared}, id, expiry)}, owner)
		// Общий канал не принадлежит одному клиенту: принятое — всем.
		if accepted, ok := l.taken(id); ok && accepted {
			l.accept(id, allOf(clients))
		}
	}
}

// protobuf отправляет хит и записывает принятое: получатели сообщения —
// владельцы его каналов среди клиентов стенда.
func protobuf(p *php, l *ledger, kind string, events []event, owner map[string]int) {
	accepted, reqs, err := p.sendProtobuf(events)
	if err != nil {
		log.Printf("хит не собран: %v", err)
		return
	}
	for i, r := range reqs {
		l.post(kind, accepted[i])
		byBody := receiversOf(r)
		for _, e := range events {
			if _, here := byBody[e.body()]; !here {
				continue
			}
			l.mark(e.id, accepted[i].ok())
			if accepted[i].ok() {
				l.accept(e.id, recipients(byBody[e.body()], owner))
			}
		}
	}
}

func recipients(chans []string, owner map[string]int) []int {
	var out []int
	for _, ch := range chans {
		if i, ok := owner[ch]; ok {
			out = append(out, i)
		}
	}
	return out
}

func allOf(clients []*client) []int {
	out := make([]int, len(clients))
	for i := range out {
		out[i] = i
	}
	return out
}

func kindName(ws, binary bool, base string, o options) string {
	name := "lp"
	if ws {
		name = "ws"
	}
	if binary {
		name += "-bin"
	} else {
		name += "-text"
	}
	switch base {
	case o.server:
		return name + "-tls"
	case o.portal:
		return name + "-portal"
	case o.mobile:
		return name + "-8893"
	default:
		return name + "-8894"
	}
}

func waitAll(clients []*client, id string, d time.Duration) bool {
	until := time.Now().Add(d)
	for time.Now().Before(until) {
		ok := true
		for _, c := range clients {
			if !c.log.has(id) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}
