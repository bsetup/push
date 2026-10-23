//go:build harness

package main

import (
	"fmt"
	"strings"
)

// explain — ответ long-polling, перешагнувший потерянное сообщение: курсор до
// него, число событий по каналам и сообщение B того же батча.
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
			return fmt.Sprintf("   ответ #%d: курсор %s, событий %d (A %d, B %d), %s пришло в нём %d-м с mid %s; первое %s %s, последнее %s %s",
				n, r.cursor, len(r.bodies), na, nb, bBody, j+1, r.mids[j], r.mids[0], r.bodies[0],
				r.mids[len(r.mids)-1], r.bodies[len(r.bodies)-1])
		}
	}
	return "   сообщение B того же батча не пришло"
}

// classify делит потерянные: «предел FR-30» — ответ, перешагнувший их, нёс
// не меньше 100 событий A или 200 всего (докачка могла срезать старшие), либо
// B того же батча тоже потеряно; «гонка» — остальное.
func classify(p *poller, want []string) (race, fr30 int) {
	where := map[string]int{}
	for n, r := range p.log {
		for _, b := range r.bodies {
			where[b] = n
		}
	}
	p.d.mu.Lock()
	defer p.d.mu.Unlock()
	for _, w := range want {
		if p.d.bodies[w] > 0 {
			continue
		}
		i := strings.LastIndex(w, "-a")
		if i < 0 {
			fr30++
			continue
		}
		n, ok := where[w[:i]+`-b"`]
		if !ok {
			fr30++
			continue
		}
		na := 0
		for _, x := range p.log[n].bodies {
			if strings.Contains(x, "-a") {
				na++
			}
		}
		if na >= 100 || len(p.log[n].bodies) >= 200 {
			fr30++
		} else {
			race++
		}
	}
	return race, fr30
}
