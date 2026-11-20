//go:build harness

package main

import (
	"fmt"
	"os"
	"sort"
	"sync"
	"time"
)

// ledger — что принято процессом: метка события → индексы клиентов, которым
// оно адресовано. Принятое (200) обязано дойти до каждого из них. Отказ 4xx
// на хит портала — дефект в любой момент; недоступность (ошибка соединения,
// 5xx от nginx) законна только в окне перезапуска или апгрейда, которое стенд
// отмечает файлом (window).
type ledger struct {
	mu        sync.Mutex
	expect    map[string][]int
	marks     map[string]bool
	published map[string]bool // события, принятые хотя бы одним POST
	posts     int
	kinds     map[string]int
	fatal     []string
	window    *window
}

func newLedger(w *window) *ledger {
	return &ledger{expect: map[string][]int{}, marks: map[string]bool{}, published: map[string]bool{},
		kinds: map[string]int{}, window: w}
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
	l.published[id] = true
}

// post учитывает исход одного POST издателя.
func (l *ledger) post(kind string, r outcome) {
	inWindow := l.window.active()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.posts++
	switch {
	case r.ok():
		l.kinds[kind+" 200"]++
	case r.refused():
		l.kinds[kind+" отказ "+r.String()]++
		l.fatal = append(l.fatal, fmt.Sprintf("%s %s: отказ сервера %s", time.Now().Format("15:04:05.000"), kind, r))
	case inWindow:
		l.kinds[kind+" недоступен в окне перезапуска"]++
	default:
		l.kinds[kind+" недоступен вне окна"]++
		l.fatal = append(
			l.fatal,
			fmt.Sprintf("%s %s: недоступен вне окна перезапуска: %s", time.Now().Format("15:04:05.000"), kind, r),
		)
	}
}

// window — окно перезапуска или апгрейда: файл, который стенд заводит перед
// systemctl stop и dpkg -i и убирает через fail_timeout nginx после /readyz
// нового процесса. Upstream, отказавший при остановке, воркер nginx не трогает
// fail_timeout (у роли bitrix-env это умолчание, 10 с) и отвечает 502. Окно
// держится ещё три секунды после файла: ответ мог уйти в последний миг.
type window struct {
	path string
	mu   sync.Mutex
	seen time.Time
}

func watchWindow(path string, stop <-chan struct{}) *window {
	w := &window{path: path}
	if path == "" {
		return w
	}
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			w.look()
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
	return w
}

func (w *window) look() bool {
	if w.path == "" {
		return false
	}
	if _, err := os.Stat(w.path); err != nil {
		return false
	}
	w.mu.Lock()
	w.seen = time.Now()
	w.mu.Unlock()
	return true
}

// opened — окно открывалось хоть раз: без этого «ни одного обрыва в окне»
// ничего не доказывает.
func (w *window) opened() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.seen.IsZero()
}

func (w *window) active() bool {
	if w.look() {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.seen.IsZero() && time.Since(w.seen) < 3*time.Second
}

// settle ждёт, пока каждое принятое дойдёт до всех своих получателей, но не
// дольше d. Доставку задерживают переподключение после SERVER_RESTART (15 с) и
// долгий опрос (transport.defaultPollTimeout).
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
