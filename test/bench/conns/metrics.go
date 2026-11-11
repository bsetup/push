//go:build harness

package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sample — память и горутины процесса сервера по его /metrics: коллекторы
// процесса и рантайма Go (internal/stats).
type sample struct {
	rss, heap, stack, goroutines float64
	ws, lp, overflow             float64
}

var scraper = &http.Client{Timeout: 10 * time.Second}

func scrape(url string) (sample, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return sample{}, err
	}
	res, err := scraper.Do(req)
	if err != nil {
		return sample{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var s sample
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			continue
		}
		switch name := line[:i]; name {
		case "process_resident_memory_bytes":
			s.rss = v
		case "go_memstats_heap_inuse_bytes":
			s.heap = v
		case "go_memstats_stack_inuse_bytes":
			s.stack = v
		case "go_goroutines":
			s.goroutines = v
		case `bsetup_push_connections{transport="websocket"}`:
			s.ws = v
		case `bsetup_push_connections{transport="longpoll"}`:
			s.lp = v
		case "bsetup_push_writer_buffer_overflow_total":
			s.overflow = v
		}
	}
	return s, sc.Err()
}

func mustScrape(url string) sample {
	s, err := scrape(url)
	if err != nil {
		panic(fmt.Sprintf("метрики сервера: %v", err))
	}
	return s
}

// peak — наибольший RSS процесса, пока идёт сценарий: опрос раз в 100 мс.
type peak struct {
	mu   sync.Mutex
	max  sample
	stop chan struct{}
	done chan struct{}
}

func watch(url string) *peak {
	p := &peak{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			if s, err := scrape(url); err == nil {
				p.mu.Lock()
				if s.rss > p.max.rss {
					p.max = s
				}
				p.mu.Unlock()
			}
			select {
			case <-p.stop:
				return
			case <-t.C:
			}
		}
	}()
	return p
}

func (p *peak) end() sample {
	close(p.stop)
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.max
}

func mib(v float64) string { return fmt.Sprintf("%.1f МиБ", v/(1<<20)) }
func kib(v float64) string { return fmt.Sprintf("%.1f КиБ", v/1024) }

// waitFor ждёт, пока метрика сервера не станет нужной.
func waitFor(url string, what string, ok func(sample) bool, within time.Duration) sample {
	until := time.Now().Add(within)
	for {
		s, err := scrape(url)
		if err == nil && ok(s) {
			return s
		}
		if time.Now().After(until) {
			panic(fmt.Sprintf("не дождались: %s (последнее: %+v, %v)", what, s, err))
		}
		time.Sleep(200 * time.Millisecond)
	}
}
