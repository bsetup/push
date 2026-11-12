//go:build harness

// Command conns — память и рассылка на живом процессе: сотни и десятки тысяч
// соединений против отдельно запущенного bsetup-pushd, цена — по его
// собственным метрикам (process_resident_memory_bytes, go_memstats_*,
// go_goroutines), а не по куче процесса теста, как у make test/load.
// Харнесс Linux-замеров приёмки (шаг 27, test/acceptance/CHECKLIST.md раздел
// В; NFR-23, аудит П7-01, П7-03):
//
//	ws        — N WebSocket, у каждого свой канал: RSS, куча, стеки на соединение
//	lp        — N припаркованных long-polling, у каждого свой канал
//	broadcast — N WebSocket на одном канале, публикация — время до каждого
//	slow      — S медленных WebSocket (маленький приёмный буфер, не читают) под
//	            всплеском публикаций: пик RSS и закрытия переполнением
//	wave      — волна переподключений: N WebSocket разом с курсором из прошлого,
//	            каждый получает докачку из M сообщений; пик RSS и время волны
//
// Собирается с тегом harness (make build/harness); сервер и харнесс — в
// контейнерах одной сети, у сервера /metrics открыт этой сети.
//
//	go run -tags harness ./test/bench/conns -scenario ws -n 10000 \
//	    -sub http://server:8080 -pub http://server:9010 -metrics http://server:9090/metrics -key k
package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"runtime/debug"
	"sync"
	"time"
)

type options struct {
	scenario, sub, pub, metrics, key string
	n, parallel, body, messages      int
	slow, burst, burstSize, rcvbuf   int
	rounds                           int
	read                             bool
	hold                             time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.scenario, "scenario", "ws", "ws, lp, broadcast, slow или wave")
	flag.StringVar(&o.sub, "sub", "http://127.0.0.1:8080", "слушатель с маршрутом sub")
	flag.StringVar(&o.pub, "pub", "http://127.0.0.1:9010", "слушатель с маршрутом pub")
	flag.StringVar(&o.metrics, "metrics", "http://127.0.0.1:9090/metrics", "/metrics сервера")
	flag.StringVar(&o.key, "key", "dev-only-insecure-key-do-not-deploy", "ключ подписи")
	flag.IntVar(&o.n, "n", 10000, "соединений")
	flag.IntVar(&o.parallel, "parallel", 64, "соединений, поднимаемых одновременно")
	flag.IntVar(&o.body, "body", 1024, "размер тела сообщения, байт")
	flag.IntVar(&o.messages, "messages", 100, "wave: сообщений в докачке каждого")
	flag.IntVar(&o.slow, "slow", 1000, "slow: медленных клиентов")
	flag.IntVar(&o.burst, "burst", 200, "slow: сообщений во всплеске")
	flag.IntVar(&o.burstSize, "burst-size", 16384, "slow: размер сообщения всплеска, байт")
	flag.IntVar(&o.rcvbuf, "rcvbuf", 4096, "slow: приёмный буфер сокета медленного клиента, байт")
	flag.IntVar(&o.rounds, "rounds", 5, "broadcast: публикаций")
	flag.BoolVar(&o.read, "read", true, "wave: клиенты читают сразу (false — молчат десять секунд)")
	flag.DurationVar(&o.hold, "hold", 0, "wave: сколько держать соединения открытыми после докачки (для профиля сервера)")
	flag.Parse()
	debug.SetGCPercent(400) // клиенту — меньше пауз сборщика; меряется сервер

	switch o.scenario {
	case "ws", "lp":
		hold(o)
	case "broadcast":
		broadcast(o)
	case "slow":
		slow(o)
	case "wave":
		wave(o)
	default:
		log.Fatalf("неизвестный сценарий %q", o.scenario)
	}
}

// openMany поднимает n соединений по parallel за раз.
func openMany(n, parallel int, open func(i int) error) time.Duration {
	start := time.Now()
	var wg sync.WaitGroup
	sem := make(chan struct{}, parallel)
	errs := make(chan error, 1)
	for i := range n {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := open(i); err != nil {
				select {
				case errs <- fmt.Errorf("соединение %d: %w", i, err):
				default:
				}
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errs:
		log.Fatal(err)
	default:
	}
	return time.Since(start)
}

// hold — простаивающие соединения: цена каждого по метрикам сервера.
func hold(o options) {
	base := mustScrape(o.metrics)
	conns := make([]net.Conn, o.n)
	d := dialer(0)
	took := openMany(o.n, o.parallel, func(i int) error {
		ch := signed(o.key, fmt.Sprintf("%032x", rand.Uint64())) //nolint:gosec // G404: канал замера
		var c net.Conn
		var err error
		if o.scenario == "ws" {
			c, _, err = openWS(d, o.sub, ch, "")
		} else {
			c, _, err = openLP(d, o.sub, ch)
		}
		conns[i] = c
		return err
	})
	want := float64(o.n)
	waitFor(o.metrics, "все соединения на учёте", func(s sample) bool {
		if o.scenario == "ws" {
			return s.ws >= want
		}
		return s.lp >= want
	}, 2*time.Minute)
	time.Sleep(3 * time.Second) // сборщик мусора сервера успевает пройти
	s := mustScrape(o.metrics)
	n := float64(o.n)
	fmt.Printf(
		"%s: соединений %d, подняты за %s (%.0f/с)\n",
		o.scenario,
		o.n,
		took.Round(time.Millisecond),
		n/took.Seconds(),
	)
	fmt.Printf("  RSS %s → %s: %s на соединение\n", mib(base.rss), mib(s.rss), kib((s.rss-base.rss)/n))
	fmt.Printf("  куча (inuse) %s → %s: %s на соединение; стеки %s → %s: %s на соединение\n",
		mib(base.heap), mib(s.heap), kib((s.heap-base.heap)/n), mib(base.stack), mib(s.stack), kib((s.stack-base.stack)/n))
	fmt.Printf(
		"  горутин %.0f → %.0f: %.1f на соединение\n",
		base.goroutines,
		s.goroutines,
		(s.goroutines-base.goroutines)/n,
	)
	for _, c := range conns {
		_ = c.Close()
	}
	waitFor(o.metrics, "соединения сняты", func(s sample) bool { return s.ws+s.lp == 0 }, 2*time.Minute)
	if after, err := scrape(o.metrics); err == nil {
		fmt.Printf("  после закрытия: RSS %s, горутин %.0f\n", mib(after.rss), after.goroutines)
	}
}
