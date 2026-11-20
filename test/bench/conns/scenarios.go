//go:build harness

package main

import (
	"bufio"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bsetup-push/internal/protocol"
)

var pubClient = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}

func bodyOf(tag string, size int) string {
	head := `{"module_id":"bench","command":"` + tag + `","params":{"pad":"`
	tail := `"}}`
	return head + strings.Repeat("x", max(0, size-len(head)-len(tail))) + tail
}

// broadcast — N подписчиков одного канала (приватного: предел соединений на
// канал — только у публичных, FR-35), публикация — время до каждого.
func broadcast(o options) {
	priv := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: канал замера
	ch := signed(o.key, priv)
	readers := make([]*bufio.Reader, o.n)
	conns := make([]net.Conn, o.n)
	d := dialer(0)
	openMany(o.n, o.parallel, func(i int) error {
		var err error
		conns[i], readers[i], err = openWS(d, o.sub, ch, "")
		return err
	})
	waitFor(o.metrics, "подписчики на учёте", func(s sample) bool { return s.ws >= float64(o.n) }, 2*time.Minute)
	got := make([]chan time.Time, o.n)
	for i := range got {
		got[i] = make(chan time.Time, o.rounds)
		go func() {
			for {
				op, body, err := readFrame(readers[i])
				if err != nil {
					return
				}
				if op == 1 && count(body) > 0 {
					got[i] <- time.Now()
				}
			}
		}()
	}
	base := mustScrape(o.metrics)
	for r := range o.rounds {
		time.Sleep(2 * time.Second) // окно коалесцирования прошлого раунда закрыто
		start := time.Now()
		if err := publish(pubClient, o.pub, priv, bodyOf(fmt.Sprintf("r%d", r), o.body), 0); err != nil {
			log.Fatal(err)
		}
		lat := make([]time.Duration, 0, o.n)
		for i := range got {
			select {
			case at := <-got[i]:
				lat = append(lat, at.Sub(start))
			case <-time.After(30 * time.Second):
				log.Fatalf("раунд %d: подписчик %d не получил сообщение за 30 с", r, i)
			}
		}
		slices.Sort(lat)
		fmt.Printf(
			"broadcast: раунд %d, подписчиков %d, тело %d байт: p50 %s, p99 %s, последний %s\n",
			r,
			o.n,
			o.body,
			lat[len(lat)/2].Round(time.Millisecond),
			lat[len(lat)*99/100].Round(time.Millisecond),
			lat[len(lat)-1].Round(time.Millisecond),
		)
	}
	s := mustScrape(o.metrics)
	fmt.Printf("  RSS %s → %s\n", mib(base.rss), mib(s.rss))
	for _, c := range conns {
		_ = c.Close()
	}
}

// slow — медленные клиенты под всплеском: пик RSS процесса и закрытия по
// переполнению буфера писателя (ADR-0043).
func slow(o options) {
	priv := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: канал замера
	ch := signed(o.key, priv)
	conns := make([]net.Conn, o.slow)
	d := dialer(o.rcvbuf)
	openMany(o.slow, o.parallel, func(i int) error {
		var err error
		conns[i], _, err = openWS(d, o.sub, ch, "")
		return err
	})
	base := waitFor(o.metrics, "медленные на учёте", func(s sample) bool { return s.ws >= float64(o.slow) }, 2*time.Minute)
	p := watch(o.metrics)
	start := time.Now()
	var wg sync.WaitGroup
	var next atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := next.Add(1); i <= int64(o.burst); i = next.Add(1) {
				if err := publish(pubClient, o.pub, priv, bodyOf(fmt.Sprintf("b%d", i), o.burstSize), 0); err != nil {
					log.Fatal(err)
				}
			}
		}()
	}
	wg.Wait()
	sent := time.Since(start)
	end := waitFor(o.metrics, "медленные сняты", func(s sample) bool { return s.ws == 0 }, 2*time.Minute)
	time.Sleep(2 * time.Second)
	top := p.end()
	limit := float64(o.slow) * 1.2 * (1 << 20)
	fmt.Printf(
		"slow: клиентов %d (SO_RCVBUF %d), всплеск %d × %d байт за %s; сняты переполнением %.0f за %s\n",
		o.slow,
		o.rcvbuf,
		o.burst,
		o.burstSize,
		sent.Round(time.Millisecond),
		end.overflow-base.overflow,
		time.Since(start).Round(time.Millisecond),
	)
	fmt.Printf(
		"  RSS до %s, пик %s (+%s, %s на клиента); куча в пике %s; N × max_buffer_bytes × 1,2 = %s\n",
		mib(base.rss),
		mib(top.rss),
		mib(top.rss-base.rss),
		kib((top.rss-base.rss)/float64(o.slow)),
		mib(top.heap),
		mib(limit),
	)
	for _, c := range conns {
		_ = c.Close()
	}
}

// wave — волна переподключений с докачкой: M сообщений в канал, затем N
// WebSocket разом с курсором до них.
func wave(o options) {
	priv := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: канал замера
	ch := signed(o.key, priv)
	// Курсор — mid опорного сообщения: его получает живой подписчик.
	c, r, err := openWS(dialer(0), o.sub, ch, "")
	if err != nil {
		log.Fatal(err)
	}
	waitFor(o.metrics, "опорный подписчик", func(s sample) bool { return s.ws >= 1 }, time.Minute)
	if perr := publish(pubClient, o.pub, priv, bodyOf("seed", 64), 3600); perr != nil {
		log.Fatal(perr)
	}
	_, body, err := readFrame(r)
	if err != nil {
		log.Fatal(err)
	}
	frames, err := protocol.DecodeLegacy(string(body))
	if err != nil || len(frames) == 0 {
		log.Fatalf("опорное сообщение не разобрано: %v", err)
	}
	cursor := frames[0].MID.String()
	_ = c.Close()
	for i := range o.messages {
		if err := publish(pubClient, o.pub, priv, bodyOf(fmt.Sprintf("w%d", i), o.body), 3600); err != nil {
			log.Fatal(err)
		}
	}
	base := waitFor(o.metrics, "опорный подписчик снят", func(s sample) bool { return s.ws == 0 }, time.Minute)

	p := watch(o.metrics)
	var complete atomic.Int64
	var finished sync.WaitGroup
	conns := make([]net.Conn, o.n)
	d := dialer(0)
	start := time.Now()
	finished.Add(o.n)
	opened := openMany(o.n, o.parallel, func(i int) error {
		var r *bufio.Reader
		var err error
		conns[i], r, err = openWS(d, o.sub, ch, cursor)
		if err != nil {
			finished.Done()
			return err
		}
		go func() {
			defer finished.Done()
			if !o.read {
				time.Sleep(10 * time.Second)
			}
			got := 0
			for got < o.messages {
				op, body, err := readFrame(r)
				if err != nil {
					return
				}
				if op == 1 {
					got += count(body)
				}
			}
			complete.Add(1)
		}()
		return nil
	})
	finished.Wait()
	took := time.Since(start)
	top := p.end()
	fmt.Printf(
		"wave: подключений %d (поднялись за %s), докачка %d × %d байт каждому; получили целиком %d за %s, клиенты читают сразу: %v\n",
		o.n,
		opened.Round(time.Millisecond),
		o.messages,
		o.body,
		complete.Load(),
		took.Round(time.Millisecond),
		o.read,
	)
	fmt.Printf(
		"  RSS до %s, пик %s (+%s, %s на подключение); куча в пике %s, горутин %.0f\n",
		mib(base.rss),
		mib(top.rss),
		mib(top.rss-base.rss),
		kib((top.rss-base.rss)/float64(o.n)),
		mib(top.heap),
		top.goroutines,
	)
	if o.hold > 0 {
		fmt.Printf("  соединения открыты ещё %s\n", o.hold)
		time.Sleep(o.hold)
	}
	for _, c := range conns {
		if c != nil {
			_ = c.Close()
		}
	}
}
