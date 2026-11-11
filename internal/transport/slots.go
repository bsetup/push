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

// Места одновременных соединений подписки (ADR-0056): limits.max_connections
// на процесс и limits.max_connections_per_addr на адрес клиента. Место
// занимает каждая подписка — WebSocket и long-polling — на всё время работы
// обработчика маршрута и освобождает его возврат обработчика, каким бы путём
// он ни случился. Публикации, /rest/ и /server-stat/ мест не занимают.

// Значения метки limit у счётчика отказов в месте — ряда
// bsetup_push_connections_refused_total (docs/deployment.md §8.1). Строки
// повторяют константы internal/stats, совпадение держит тест проводки в
// internal/app.
const (
	// LimitProcess — занято limits.max_connections мест процесса.
	LimitProcess = "process"
	// LimitAddr — занято limits.max_connections_per_addr мест адреса.
	LimitAddr = "addr"
)

// addrShards — число шардов карты адресов. Блокировка у каждого своя, и
// допуск двух разных адресов сталкивается на ней лишь в одном случае из
// addrShards; общей блокировки на подключении нет вовсе.
const addrShards = 64

// slotError — отказ в месте: код 4029 → HTTP 429, как у ограничителя частоты
// (ADR-0018). Своего кода у предела нет: таблица кодов принадлежит контракту,
// а «Too many connections» — ровно этот случай (ADR-0056).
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

// slots — учёт мест. Предел процесса — атомарный счётчик: место берётся
// сравнением с обменом, и счётчик не превышает предела ни в какой гонке.
// Предел адреса — карта «адрес → занято мест» под шардами; запись адреса
// удаляется, когда его последнее место освобождено: записи есть только у
// адресов с живыми соединениями, и память карты не превышает их пика.
type slots struct {
	maxProcess int64
	maxAddr    int
	process    atomic.Int64

	// shards — nil, если предела адреса нет: тогда адрес не хешируется вовсе.
	shards []addrShard
	seed   maphash.Seed

	// Отказы собраны заранее: поток отвергнутых подключений не должен
	// стоить выделения памяти на каждое.
	fullProcess, fullAddr *slotError
}

type addrShard struct {
	mu   sync.Mutex
	held map[string]int
}

// newSlots собирает учёт с пределами процесса и адреса; ноль и меньше —
// без предела.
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

// slot — занятое место. Нулевое значение — место без предела: освобождать
// нечего.
type slot struct {
	owner   *slots
	key     string
	process bool
	addr    bool
}

// acquire занимает место адреса key, затем место процесса. Адрес — первым:
// поток отказов одного адреса тогда не касается общего счётчика. Если отказал
// процесс, место адреса возвращается тут же.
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

// release освобождает место. Вызывается ровно один раз — отложенным вызовом
// там, где место занято.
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

// addrs — число адресов с занятыми местами. Нужно тесту на рост памяти:
// наблюдать карту снаружи нечем, а утечка записей проявилась бы только на
// боевом потоке адресов.
func (s *slots) addrs() int {
	n := 0
	for i := range s.shards {
		s.shards[i].mu.Lock()
		n += len(s.shards[i].held)
		s.shards[i].mu.Unlock()
	}
	return n
}

// held — обработчик подписки, который держит место соединения, пока работает.
// Это единственная точка решения «пускать ли соединение»: обвязка маршрута
// (route) уже отвергла v5, чужого арендатора и превышение частоты, а
// обработчик ещё ничего не начал — ни апгрейда WebSocket, ни разбора
// CHANNEL_ID. Отказ уходит в общую точку отображения (failRequest) и
// отвечает 4029 → HTTP 429 тем же путём, что ограничитель частоты; у
// WebSocket — обычным ответом HTTP до 101 (ADR-0056).
//
// Место освобождает отложенный вызов: возврат обработчика — ответ, таймаут,
// уход клиента, закрытие сессии, остановка процесса — и паника в нём.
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

// slotRefused сообщает об отказе в месте: метрика — каждый отказ, журнал —
// одна запись на окно по пределу (NFR-13, NFR-14). Ключ прореживания — сам
// предел, а не адрес: адресов сколько угодно, а сообщает запись о пределе.
func (s *Server) slotRefused(rq *request, transport string, refused *slotError) {
	s.metrics.ConnectionRefused(refused.limit)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "slots/"+refused.limit,
		"соединение подписки отклонено: заняты все места предела соединений",
		slog.String("limit", refused.limit), slog.Int("max", refused.size),
		slog.String("transport", transport), slog.String("client", clientText(rq.client)))
}
