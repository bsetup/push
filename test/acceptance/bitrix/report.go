//go:build harness

package main

import (
	"fmt"
	"sort"
	"strings"
)

// report печатает итог по видам клиентов и возвращает код выхода: ненулевой —
// если хоть одно принятое не дошло, mid пошёл назад, событие пришло дважды,
// клиент остановился с ошибкой, публикация получила отказ 4xx или процесс был
// недоступен вне окна перезапуска, подписчик WebSocket не увидел
// SERVER_RESTART каждого перезапуска или подписка оборвалась в окне
// перечитывания. Long-polling SERVER_RESTART не требует: он идёт с
// expiry = 0 и в историю не пишется (FR-28), поэтому клиент, который в момент
// остановки был между опросами, законно его не видит.
func report(clients []*client, l *ledger, t trafficOptions, reloadWin *window) int {
	type sum struct{ clients, lost, inverted, dups, restartsMin, restartsMax int }
	kinds := map[string]*sum{}
	closes := map[int]int{}
	statuses := map[int]int{}
	lost := map[int]int{}
	l.mu.Lock()
	for id, idx := range l.expect {
		for _, i := range idx {
			if !clients[i].log.has(id) {
				lost[i]++
			}
		}
	}
	l.mu.Unlock()

	failed := false
	reloadGot, drops := 0, 0
	for i, c := range clients {
		c.log.mu.Lock()
		s := kinds[c.name]
		if s == nil {
			s = &sum{restartsMin: c.log.restarts}
			kinds[c.name] = s
		}
		s.clients++
		s.lost += lost[i]
		s.inverted += c.log.inverted
		for _, n := range c.log.got {
			if n > 1 {
				s.dups += n - 1
			}
		}
		s.restartsMin = min(s.restartsMin, c.log.restarts)
		s.restartsMax = max(s.restartsMax, c.log.restarts)
		for code, n := range c.log.closes {
			closes[code] += n
		}
		for code, n := range c.log.statuses {
			statuses[code] += n
		}
		if c.log.err != nil {
			fmt.Printf("FAIL клиент %s остановился: %v\n", c.name, c.log.err)
			failed = true
		}
		if c.ws && c.log.restarts < t.restarts {
			fmt.Printf("FAIL клиент %s увидел SERVER_RESTART %d раз из %d перезапусков\n", c.name, c.log.restarts, t.restarts)
			failed = true
		}
		if c.log.drops > 0 {
			fmt.Printf("FAIL клиент %s: подписка обрывалась в окне перечитывания %d раз\n", c.name, c.log.drops)
			failed = true
		}
		reloadGot += c.log.reloadGot
		drops += c.log.drops
		c.log.mu.Unlock()
	}

	names := make([]string, 0, len(kinds))
	for n := range kinds {
		names = append(names, n)
	}
	sort.Strings(names)
	var total sum
	for _, n := range names {
		s := kinds[n]
		fmt.Printf("     %-15s клиентов %d: потеряно %d, инверсий %d, повторов %d, SERVER_RESTART %d–%d\n",
			n, s.clients, s.lost, s.inverted, s.dups, s.restartsMin, s.restartsMax)
		total.lost += s.lost
		total.inverted += s.inverted
		total.dups += s.dups
	}
	expected := 0
	l.mu.Lock()
	for _, idx := range l.expect {
		expected += len(idx)
	}
	posts := make([]string, 0, len(l.kinds))
	for k, v := range l.kinds {
		posts = append(posts, fmt.Sprintf("%s: %d", k, v))
	}
	published, sent, fatal := len(l.published), l.posts, append([]string(nil), l.fatal...)
	l.mu.Unlock()
	sort.Strings(posts)
	fmt.Printf("     POST издателей (%d): %s\n", sent, strings.Join(posts, ", "))
	fmt.Printf("     коды закрытия WebSocket: %v; статусы отказов подписки: %v\n", closes, statuses)
	if reloadWin.opened() {
		fmt.Printf("     окно перечитывания: доставлено %d, обрывов подписки %d\n", reloadGot, drops)
	}
	for _, f := range fatal[:min(20, len(fatal))] {
		fmt.Printf("FAIL публикация: %s\n", f)
	}
	if len(fatal) > 0 {
		failed = true
	}
	fmt.Printf("итог: принято событий %d (POST %d), доставок ожидалось %d; потеряно %d, инверсий %d, повторов %d\n",
		published, sent, expected, total.lost, total.inverted, total.dups)
	if total.lost > 0 {
		gone := missing(clients, l)
		fmt.Printf("     не дошло (первые 20): %s\n", strings.Join(gone[:min(20, len(gone))], ", "))
	}
	if failed || total.lost+total.inverted+total.dups > 0 || expected == 0 {
		return 1
	}
	return 0
}
