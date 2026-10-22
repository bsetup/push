//go:build harness

package main

import "sync"

// clientLog — что увидел клиент: доставки по меткам, порядок mid, коды.
type clientLog struct {
	mu       sync.Mutex
	got      map[string]int
	max      string
	inverted int
	restarts int
	closes   map[int]int
	statuses map[int]int
	err      error
}

func newClientLog() *clientLog {
	return &clientLog{got: map[string]int{}, closes: map[int]int{}, statuses: map[int]int{}}
}

func (l *clientLog) delivered(mid, id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got[id]++
	if mid < l.max {
		l.inverted++
	}
	if mid > l.max {
		l.max = mid
	}
}

func (l *clientLog) has(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.got[id] > 0
}

func (l *clientLog) serverRestart()  { l.mu.Lock(); l.restarts++; l.mu.Unlock() }
func (l *clientLog) closed(code int) { l.mu.Lock(); l.closes[code]++; l.mu.Unlock() }
func (l *clientLog) status(code int) { l.mu.Lock(); l.statuses[code]++; l.mu.Unlock() }
func (l *clientLog) fatal(err error) { l.mu.Lock(); l.err = err; l.mu.Unlock() }
