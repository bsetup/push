// Package hub — локальный реестр соединений процесса: кто на каких каналах
// висит прямо сейчас. Портом не является и драйверов не имеет — он есть
// всегда и живёт только в памяти (docs/architecture.md §3).
//
// Реестр шардирован по приватному каналу: 256 шардов, каждый под своим
// RWMutex. Публичный канал самостоятельной сущностью не является — это
// псевдоним приватного, и карта трансляции живёт здесь же (§7.2), как
// pubChannels оригинала.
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

// Metrics — наблюдаемость реестра глазами реестра: о чём он сообщает наружу —
// закрытие соединения переполнением буфера писателя (ADR-0005) и вытеснение
// лимитом канала (FR-35). Интерфейс объявлен здесь, у потребителя (NFR-08);
// ведёт метрики internal/stats.
type Metrics interface {
	WriterOverflow()
	ConnectionEvicted()
}

// nopMetrics — метрики, которых нет: реестр собирается и без них, а
// разыменование nil на каждой доставке стоило бы дороже пустого вызова.
type nopMetrics struct{}

func (nopMetrics) WriterOverflow()    {}
func (nopMetrics) ConnectionEvicted() {}

// Hub — реестр соединений.
type Hub struct {
	shards      [shardCount]shard
	bufferBytes int64
	metrics     Metrics
	log         *slog.Logger

	// repeats прореживает записи о закрытии соединений реестром: и
	// переполнение, и вытеснение устраивает клиент, и запись на каждое
	// соединение заливала бы журнал (Ф-В3).
	repeats *logrepeat.Repeats

	// attachPause и detachPause — швы теста гонки псевдонимов (П4-03): зовутся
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
// в порядке подключения: вытеснение по лимиту забирает самое старое, и
// порядок — это его единственный источник (FR-35). alias и declared — карта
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
// каналы, а не соединения: это поле channels записи /server-stat/
// (docs/compatibility.md §9.2), у оригинала — размер карты connections.
// Псевдонимы не в счёт: публичный канал самостоятельной сущностью не является.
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
