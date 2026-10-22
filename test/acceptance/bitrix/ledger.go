//go:build harness

package main

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// ledger — что принято сервером: метка события → индексы клиентов, которым
// оно адресовано. Принятое (200) обязано дойти до каждого из них.
type ledger struct {
	mu     sync.Mutex
	expect map[string][]int
	marks  map[string]bool
	events int
	posts  map[string]int
}

// mark записывает, принят ли POST с событием id; taken — что записано.
func (l *ledger) mark(id string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.marks[id] = ok
}

func (l *ledger) taken(id string) (accepted, known bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	accepted, known = l.marks[id]
	return accepted, known
}

func (l *ledger) accept(id string, clients []int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expect[id] = append(l.expect[id], clients...)
	l.events++
}

func (l *ledger) post(kind string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ok {
		l.posts[kind+" 200"]++
	} else {
		l.posts[kind+" отказ"]++
	}
}

// settle ждёт, пока каждое принятое дойдёт до всех своих получателей, но не
// дольше d: переподключение после SERVER_RESTART — 15 с, долгий опрос — 40 с.
func settle(clients []*client, l *ledger, d time.Duration) {
	until := time.Now().Add(d)
	for time.Now().Before(until) {
		if len(missing(clients, l)) == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func missing(clients []*client, l *ledger) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for id, idx := range l.expect {
		for _, i := range idx {
			if !clients[i].log.has(id) {
				out = append(out, fmt.Sprintf("%s→%s", id, clients[i].name))
			}
		}
	}
	sort.Strings(out)
	return out
}
