package transport

import (
	"fmt"
	"hash/maphash"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/protocol"
)

const (
	LimitProcess = "process"

	LimitAddr = "addr"
)

const addrShards = 64

type slotError struct {
	limit string
	size  int
}

func (e *slotError) Error() string {
	if e.limit == LimitAddr {
		return fmt.Sprintf("заняты все %d мест соединений адреса клиента", e.size)
	}
	return fmt.Sprintf("заняты все %d мест соединений процесса", e.size)
}

func (e *slotError) Code() protocol.Code { return protocol.CodeTooManyConnections }

type slots struct {
	maxProcess int64
	maxAddr    int
	process    atomic.Int64

	shards []addrShard
	seed   maphash.Seed

	// Отказы собраны заранее, чтобы не выделять память на каждый отказ.
	fullProcess, fullAddr *slotError
}

type addrShard struct {
	mu   sync.Mutex
	held map[string]int
}

func newSlots(maxProcess, maxAddr int) *slots {
	s := &slots{
		maxProcess:  int64(max(maxProcess, 0)),
		maxAddr:     max(maxAddr, 0),
		seed:        maphash.MakeSeed(),
		fullProcess: &slotError{limit: LimitProcess, size: maxProcess},
		fullAddr:    &slotError{limit: LimitAddr, size: maxAddr},
	}
	if s.maxAddr > 0 {
		s.shards = make([]addrShard, addrShards)
		for i := range s.shards {
			s.shards[i].held = map[string]int{}
		}
	}
	return s
}

type slot struct {
	owner   *slots
	key     string
	process bool
	addr    bool
}

// Адрес проверяется первым, чтобы поток отказов не касался счётчика процесса.
func (s *slots) acquire(key string) (slot, *slotError) {
	sl := slot{owner: s, key: key}
	if s.maxAddr > 0 {
		if !s.takeAddr(key) {
			return slot{}, s.fullAddr
		}
		sl.addr = true
	}
	if s.maxProcess > 0 {
		if !s.takeProcess() {
			sl.release()
			return slot{}, s.fullProcess
		}
		sl.process = true
	}
	return sl, nil
}

// release вызывается один раз для каждого занятого места.
func (sl slot) release() {
	if sl.process {
		sl.owner.process.Add(-1)
	}
	if sl.addr {
		sl.owner.releaseAddr(sl.key)
	}
}

func (s *slots) takeProcess() bool {
	for {
		n := s.process.Load()
		if n >= s.maxProcess {
			return false
		}
		if s.process.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (s *slots) shard(key string) *addrShard {
	return &s.shards[maphash.String(s.seed, key)%addrShards]
}

func (s *slots) takeAddr(key string) bool {
	sh := s.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n := sh.held[key]
	if n >= s.maxAddr {
		return false
	}
	sh.held[key] = n + 1
	return true
}

func (s *slots) releaseAddr(key string) {
	sh := s.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if n := sh.held[key]; n > 1 {
		sh.held[key] = n - 1
		return
	}
	delete(sh.held, key)
}

func (s *slots) addrs() int {
	n := 0
	for i := range s.shards {
		s.shards[i].mu.Lock()
		n += len(s.shards[i].held)
		s.shards[i].mu.Unlock()
	}
	return n
}

func (s *Server) held(transport string, h handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, rq *request) error {
		sl, refused := s.slots.acquire(clientKey(rq.client))
		if refused != nil {
			s.slotRefused(rq, transport, refused)
			return refused
		}
		defer sl.release()
		return h(w, rq)
	}
}

// Ключ прореживания не содержит адрес: их число не ограничено.
func (s *Server) slotRefused(rq *request, transport string, refused *slotError) {
	s.metrics.ConnectionRefused(refused.limit)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "slots/"+refused.limit,
		"соединение подписки отклонено: заняты все места предела соединений",
		slog.String("limit", refused.limit), slog.Int("max", refused.size),
		slog.String("transport", transport), slog.String("client", clientText(rq.client)))
}
