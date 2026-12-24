//go:build harness

package main

import (
	"fmt"
	"strings"
)

func explain(p *poller, lost string) string {
	i := strings.LastIndex(lost, "-a")
	if i < 0 {
		return "   потеряно сообщение B: батч целиком"
	}
	bBody := lost[:i] + `-b"`
	for n, r := range p.log {
		for j, b := range r.bodies {
			if b != bBody {
				continue
			}
			na, nb := 0, 0
			for _, x := range r.bodies {
				if strings.Contains(x, "-b") {
					nb++
				} else {
					na++
				}
			}
			return fmt.Sprintf(
				"   ответ #%d: курсор %s, событий %d (A %d, B %d), %s пришло в нём %d-м с mid %s; первое %s %s, последнее %s %s",
				n,
				r.cursor,
				len(r.bodies),
				na,
				nb,
				bBody,
				j+1,
				r.mids[j],
				r.mids[0],
				r.bodies[0],
				r.mids[len(r.mids)-1],
				r.bodies[len(r.bodies)-1],
			)
		}
	}
	return "   сообщение B того же батча не пришло"
}

// Неизвестный mid классифицируется как гонка, а не предел FR-30.
func classify(p *poller, want []string, mids map[string]string) (race, fr30 int) {
	p.d.mu.Lock()
	defer p.d.mu.Unlock()
	for _, w := range want {
		if p.d.bodies[w] > 0 {
			continue
		}
		mid, ok := mids[w]
		if ok && truncatedBefore(p.log, mid, channelOf(w)) {
			fr30++
		} else {
			race++
		}
	}
	return race, fr30
}

func truncatedBefore(log []resp, mid, ch string) bool {
	for _, r := range log {
		if r.cursor == "" || r.cursor >= mid {
			continue
		}
		oldest, n := "", 0
		for j, b := range r.bodies {
			if channelOf(b) != ch {
				continue
			}
			n++
			if oldest == "" || r.mids[j] < oldest {
				oldest = r.mids[j]
			}
		}
		if oldest > mid && (n >= 100 || len(r.bodies) >= 200) {
			return true
		}
	}
	return false
}

func channelOf(body string) string {
	if strings.Contains(body, "-a") {
		return "A"
	}
	return "B"
}

func knownMids(pollers []*poller, wss []*wsClient) map[string]string {
	mids := map[string]string{}
	collect := func(d *delivered) {
		d.mu.Lock()
		defer d.mu.Unlock()
		for b, m := range d.mids {
			mids[b] = m
		}
	}
	for _, w := range wss {
		collect(&w.d)
	}
	for _, p := range pollers {
		collect(&p.d)
	}
	return mids
}
