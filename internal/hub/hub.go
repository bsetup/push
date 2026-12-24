// Package hub — локальный реестр соединений процесса: кто на каких каналах
// висит прямо сейчас. Это не порт: драйверов у него нет, он есть всегда и
// живёт только в памяти (site/content/docs/architecture/state.md §3).
//
// Реестр шардирован по приватному каналу: shardCount шардов, каждый под своим
// RWMutex. Публичный канал — псевдоним приватного, и карта трансляции живёт
// здесь же (site/content/docs/architecture/delivery.md §7.2, alias.go), как pubChannels оригинала.
package hub

import (
	"log/slog"
	"sync"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/logrepeat"
)

// shardCount — число шардов реестра. Идентификаторы каналов порождаются как
// md5, поэтому старший байт распределён равномерно и годится в номер шарда
// без дополнительного хеширования.
const shardCount = 256

// defaultBufferBytes — предел буфера писателя в байтах, когда он не задан:
// умолчание server.max_buffer_bytes.
const defaultBufferBytes = 1 << 20

// Options — параметры реестра. BufferBytes — server.max_buffer_bytes: предел
// очереди соединения, единственный (ADR-0043).
type Options struct {
	BufferBytes int64
	Metrics     Metrics
	Logger      *slog.Logger
}

// Metrics — события реестра для метрик: закрытие соединения переполнением
// буфера писателя (ADR-0005) и вытеснение лимитом канала (FR-35). Интерфейс
// объявлен здесь, у потребителя (NFR-08); реализует его internal/stats.
type Metrics interface {
	WriterOverflow()
	ConnectionEvicted()
}

// nopMetrics — метрики, которых нет: реестр собирается и без них, а вызов
// через nil-интерфейс паниковал бы.
type nopMetrics struct{}

func (nopMetrics) WriterOverflow()    {}
func (nopMetrics) ConnectionEvicted() {}

type Hub struct {
	shards      [shardCount]shard
	bufferBytes int64
	metrics     Metrics
	log         *slog.Logger

	// repeats прореживает записи о закрытиях соединений реестром (logrepeat):
	// и переполнение, и вытеснение устраивает клиент (см. drop).
	repeats *logrepeat.Repeats

	// attachPause и detachPause — швы теста гонки псевдонимов: зовутся
	// вне блокировок между шагом карты псевдонимов и шагом списка соединений
	// канала — у attach после объявления псевдонимов, у detach после снятия
	// членства. В работе nil, и проверка на nil — вся их цена.
	attachPause func()
	detachPause func()
}

// key — ключ реестра. Арендатор входит в ключ, а не в отдельную карту:
// изоляция обязана держаться на самом ключе, иначе совпадение идентификаторов
// каналов у двух порталов утекло бы в чужую подписку (FR-43).
type key struct {
	tenant string
	id     channel.ID
}

// shard — часть реестра под собственной блокировкой. conns хранит соединения
// в порядке подключения: вытеснение по лимиту забирает самое старое (FR-35),
// и другого источника порядка у него нет. alias и declared — карта
// псевдонимов и счётчик их объявлений; живут в шарде публичного
// идентификатора (alias.go, ADR-0038).
type shard struct {
	mu       sync.RWMutex
	conns    map[key][]*Conn
	alias    map[key]channel.ID
	declared map[aliasRef]int
}

// New собирает реестр; незаданные поля Options получают умолчания. Другого
// способа получить рабочий реестр нет: карты шардов заводит только New, и
// нулевой Hub упал бы на первой же подписке.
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

// BufferBytes — предел буфера писателя одного соединения в байтах
// (server.max_buffer_bytes, ADR-0043): писатель транспорта отдаёт окно
// коалесцирования кадром, дойдя до его половины.
func (h *Hub) BufferBytes() int64 { return h.bufferBytes }

// Channels — число каналов, у которых есть локальные подписчики. Считаются
// каналы, а не соединения: это поле channels записи процесса в реестре
// процессов (inspect -processes), у оригинала — размер карты connections
// (adapter.js:182). Псевдонимы не в счёт: публичный канал — псевдоним
// приватного.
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
