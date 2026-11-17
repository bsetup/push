//go:build harness

package main

import (
	"fmt"
	"log"
	"math/rand/v2"
	"time"
)

// runPHP — формы хита модуля pull, каждая на 150 получателях с живыми
// подписчиками WebSocket через домен портала: [100+50] одним Request,
// [60+60] одним Request, текстовый путь двумя POST (100 и 50 каналов), и
// getOnlineChannels пачками channelStats. Каждый получатель обязан получить
// своё ровно один раз (ADR-0032).
func runPHP(o options) int {
	const n = 150
	chans := make([]string, n)
	subs := make([]*client, n)
	stop := make(chan struct{})
	defer close(stop)
	for i := range chans {
		chans[i] = fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: канал проверки, не секрет
		subs[i] = &client{
			name: fmt.Sprintf("ws%d", i), ws: true, base: o.subscriberBases()[0], channel: o.signed(chans[i]), o: o,
			log: newClientLog(), http: httpClient(), stopped: make(chan struct{}),
		}
		go subs[i].run(stop)
	}
	p := newPHP(o)
	failures := 0
	check := func(ok bool, format string, args ...any) {
		status := "OK  "
		if !ok {
			status = "FAIL"
			failures++
		}
		fmt.Printf("%s %s\n", status, fmt.Sprintf(format, args...))
	}

	// getOnlineChannels: подписчики стоят в реестре — метки присутствия есть.
	var online map[string]bool
	var err error
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
		if online, err = p.online(chans); err == nil && len(online) == n {
			break
		}
	}
	check(err == nil && len(online) == n, "getOnlineChannels (channelStats пачками по %d): онлайн %d из %d, ошибка %v",
		maxChannelsPerRequest-1, len(online), n, err)

	expiry := o.expiry
	deliveredTo := func(id string, idx []int) int {
		got := 0
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(100 * time.Millisecond) {
			got = 0
			for _, i := range idx {
				if subs[i].log.has(id) {
					got++
				}
			}
			if got == len(idx) {
				break
			}
		}
		return got
	}
	strayTo := func(id string, idx []int) int {
		got := 0
		for _, i := range idx {
			if subs[i].log.has(id) {
				got++
			}
		}
		return got
	}
	rangeOf := func(a, b int) []int {
		var out []int
		for i := a; i < b; i++ {
			out = append(out, i)
		}
		return out
	}

	a := newEvent(chans, "hit-100+50", expiry)
	reqs := requests([]event{a})
	shape := []int{}
	for _, m := range reqs[0].GetIncomingMessages().GetMessages() {
		shape = append(shape, len(m.GetReceivers()))
	}
	accepted, _, err := p.sendProtobuf([]event{a})
	check(len(reqs) == 1 && fmt.Sprint(shape) == "[100 50]" && err == nil && accepted[0].ok(),
		"хит [100+50]: Request %d, сообщений %v, POST принят %v", len(reqs), shape, accepted)
	check(deliveredTo(a.id, rangeOf(0, n)) == n, "хит [100+50]: доставлено %d из %d", deliveredTo(a.id, rangeOf(0, n)), n)

	b1 := newEvent(chans[:60], "hit-60+60-a", expiry)
	b2 := newEvent(chans[60:120], "hit-60+60-b", expiry)
	reqs = requests([]event{b1, b2})
	shape = shape[:0]
	for _, m := range reqs[0].GetIncomingMessages().GetMessages() {
		shape = append(shape, len(m.GetReceivers()))
	}
	accepted, _, err = p.sendProtobuf([]event{b1, b2})
	check(len(reqs) == 1 && fmt.Sprint(shape) == "[60 60]" && err == nil && accepted[0].ok(),
		"хит [60+60]: Request %d, сообщений %v, POST принят %v", len(reqs), shape, accepted)
	check(deliveredTo(b1.id, rangeOf(0, 60)) == 60 && deliveredTo(b2.id, rangeOf(60, 120)) == 60,
		"хит [60+60]: доставлено %d и %d из 60", deliveredTo(b1.id, rangeOf(0, 60)), deliveredTo(b2.id, rangeOf(60, 120)))
	// Чужим — ни одному из двух событий ни в одном диапазоне: своим они уже
	// дошли той же рассылкой, лишнее пришло бы следом за ними.
	time.Sleep(time.Second)
	stray := strayTo(b1.id, rangeOf(60, 150)) + strayTo(b2.id, append(rangeOf(0, 60), rangeOf(120, 150)...))
	check(stray == 0, "хит [60+60]: чужим получателям доставлено %d", stray)

	c := newEvent(chans, "text-150", expiry)
	groups, ok := p.sendText(c)
	check(
		len(groups) == 2 && len(groups[0]) == commandPerHit && len(groups[1]) == n-commandPerHit && ok[0].ok() && ok[1].ok(),
		"текстовый путь: POST %d (каналов %d и %d), приняты %v",
		len(groups),
		len(groups[0]),
		len(groups[len(groups)-1]),
		ok,
	)
	check(
		deliveredTo(c.id, rangeOf(0, n)) == n,
		"текстовый путь: доставлено %d из %d",
		deliveredTo(c.id, rangeOf(0, n)),
		n,
	)

	dups, inverted := 0, 0
	for _, s := range subs {
		s.log.mu.Lock()
		for _, k := range s.log.got {
			if k > 1 {
				dups += k - 1
			}
		}
		inverted += s.log.inverted
		s.log.mu.Unlock()
	}
	check(dups == 0 && inverted == 0, "повторов %d, инверсий %d", dups, inverted)
	if failures > 0 {
		log.Printf("форм хита не прошло: %d", failures)
		return 1
	}
	return 0
}
