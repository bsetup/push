package hub

import (
	"log/slog"
	"sync"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/logrepeat"
)

const shardCount = 256

const defaultBufferBytes = 1 << 20

type Options struct {
	BufferBytes int64
	Metrics     Metrics
	Logger      *slog.Logger
}

type Metrics interface {
	WriterOverflow()
	ConnectionEvicted()
}

type nopMetrics struct{}

func (nopMetrics) WriterOverflow()    {}
func (nopMetrics) ConnectionEvicted() {}

type Hub struct {
	shards      [shardCount]shard
	bufferBytes int64
	metrics     Metrics
	log         *slog.Logger

	repeats *logrepeat.Repeats

	// Тестовые паузы attach и detach вызываются вне блокировок между шагами псевдонима и членства.
	attachPause func()
	detachPause func()
}

type key struct {
	tenant string
	id     channel.ID
}

// conns хранит порядок подключения для вытеснения старейшего (FR-35).
type shard struct {
	mu       sync.RWMutex
	conns    map[key][]*Conn
	alias    map[key]channel.ID
	declared map[aliasRef]int
}

// Нулевой Hub не готов к работе: карты шардов создаёт New.
func New(o Options) *Hub {
	h := &Hub{bufferBytes: o.BufferBytes, metrics: o.Metrics, log: o.Logger,
		repeats: logrepeat.New(logrepeat.DefaultWindow, nil)}
	if h.bufferBytes <= 0 {
		h.bufferBytes = defaultBufferBytes
	}
	if h.metrics == nil {
		h.metrics = nopMetrics{}
	}
	if h.log == nil {
		h.log = slog.Default()
	}
	for i := range h.shards {
		h.shards[i].conns = map[key][]*Conn{}
		h.shards[i].alias = map[key]channel.ID{}
		h.shards[i].declared = map[aliasRef]int{}
	}
	return h
}

func (h *Hub) BufferBytes() int64 { return h.bufferBytes }

func (h *Hub) Channels() int {
	total := 0
	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		total += len(sh.conns)
		sh.mu.RUnlock()
	}
	return total
}

func (h *Hub) shardOf(id channel.ID) *shard { return &h.shards[id[0]] }
