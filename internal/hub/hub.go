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
	"context"
	"log/slog"
	"slices"
	"sync"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// shardCount — число шардов реестра. Идентификаторы каналов порождаются как
// md5, поэтому старший байт распределён равномерно и годится в номер шарда
// без дополнительного хеширования.
const shardCount = 256

// defaultBuffer — число мест в очереди писателя на соединение. Ключа
// конфигурации у него нет: память соединения ограничивает предел в байтах
// (server.max_buffer_bytes, ADR-0043), а число мест — лишь всплеск мелких
// сообщений за одну запись в сокет (ADR-0005).
const defaultBuffer = 64

// defaultBufferBytes — предел буфера писателя в байтах, когда он не задан:
// умолчание server.max_buffer_bytes.
const defaultBufferBytes = 1 << 20

// Options — параметры реестра. Buffer вынесен в опции ради тестов: проверить
// переполнение на боевом значении означало бы гонять шестьдесят четыре
// сообщения ради одного утверждения. BufferBytes — server.max_buffer_bytes.
type Options struct {
	Buffer      int
	BufferBytes int64
	Metrics     Metrics
	Logger      *slog.Logger
}

// Metrics — наблюдаемость реестра глазами реестра: единственное, о чём он
// сообщает наружу, — закрытие соединения переполнением буфера писателя
// (ADR-0005). Интерфейс объявлен здесь, у потребителя (NFR-08); ведёт метрики
// internal/stats.
type Metrics interface {
	WriterOverflow()
}

// nopMetrics — метрики, которых нет: реестр собирается и без них, а
// разыменование nil на каждой доставке стоило бы дороже пустого вызова.
type nopMetrics struct{}

func (nopMetrics) WriterOverflow() {}

// Hub — реестр соединений.
type Hub struct {
	shards      [shardCount]shard
	buffer      int
	bufferBytes int64
	metrics     Metrics
	log         *slog.Logger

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

func New(o Options) *Hub {
	h := &Hub{buffer: o.Buffer, bufferBytes: o.BufferBytes, metrics: o.Metrics, log: o.Logger}
	if h.buffer <= 0 {
		h.buffer = defaultBuffer
	}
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

// Add регистрирует соединение по всем каналам подписки и возвращает его.
// maxPerChannel — лимит связей канала: проверяется только у каналов с
// публичной частью, и при превышении самая старая связь закрывается, а новое
// соединение принимается всегда (FR-35). Нулевой лимит означает «не
// проверять».
//
// Связь с приватным каналом у соединения одна, сколько бы элементов подписки
// этот канал ни называли, — как во множестве соединений оригинала
// (adapter.js:31-58): копии на элемент и вытеснения самого себя быть не может.
func (h *Hub) Add(tenant string, refs []channel.Ref, maxPerChannel int) *Conn {
	c := &Conn{
		tenant: tenant,
		refs:   slices.Clone(refs),
		out:    make(chan *protocol.Outgoing, h.buffer),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.binds = bindingsOf(c.refs)

	var evicted []*Conn
	for _, b := range c.binds {
		if victim := h.attach(c, b, maxPerChannel); victim != nil {
			evicted = append(evicted, victim)
		}
	}

	// Вытеснение — вне блокировки шарда: выбывающее соединение снимается со
	// всех своих каналов, а они лежат в других шардах.
	for _, victim := range evicted {
		h.drop(victim, ReasonEvicted)
	}
	return c
}

// attach регистрирует соединение на одном приватном канале и возвращает
// вытесненное лимитом соединение, если оно нашлось.
//
// Псевдонимы объявляются раньше членства в списке канала: так у всякого
// соединения, которое уже видно в списке, объявление учтено, и снятие, идущее
// следом, не опустит счётчик ниже настоящего (ADR-0038).
func (h *Hub) attach(c *Conn, b binding, maxPerChannel int) *Conn {
	for _, pub := range b.publics {
		h.declare(c.tenant, pub, b.private)
	}
	if len(b.publics) > 0 && h.attachPause != nil {
		h.attachPause()
	}

	var victim *Conn
	sh := h.shardOf(b.private)
	sh.mu.Lock()
	if c.closed() {
		// Соединение выбыло, пока Add подключал его каналы по одному
		// (переполнилось от рассылки по уже подключённым): в оставшиеся
		// списки оно не встаёт — иначе засчиталось бы в max_conn_per_channel
		// и вытеснило бы живое (П4-16). drop закрывает соединение раньше,
		// чем снимает членство, поэтому либо он увидит членство, добавленное
		// здесь, либо здесь видно закрытие. Объявления этого шага членства не
		// получили — они снимаются тут же.
		sh.mu.Unlock()
		for _, pub := range b.publics {
			h.undeclare(c.tenant, pub, b.private)
		}
		return nil
	}
	k := key{tenant: c.tenant, id: b.private}
	list := sh.conns[k]
	list = append(list, c)
	if len(b.publics) > 0 && maxPerChannel > 0 && len(list) > maxPerChannel {
		victim = list[0]
		list = slices.Delete(list, 0, 1)
	}
	sh.conns[k] = list
	sh.mu.Unlock()

	if victim != nil {
		// Членство вытесненного в этом канале снято здесь, под блокировкой
		// шарда, — значит, здесь же снимаются и его объявления для канала:
		// когда до него дойдёт drop, членства в канале у него уже не будет.
		h.undeclareFor(victim, b.private)
	}
	return victim
}

// Remove снимает соединение с учёта: клиент ушёл или запрос завершился.
func (h *Hub) Remove(c *Conn) { h.drop(c, ReasonRemoved) }

// drop снимает соединение со всех его каналов и закрывает его причиной r.
// Повторный вызов безвреден: причину сохраняет первый, а снимается только то
// членство, которое ещё есть.
//
// Соединение закрывается раньше, чем снимается его членство: Add, ещё
// подключающий каналы, иначе добавил бы закрытое соединение в список уже
// после снятия (П4-16).
func (h *Hub) drop(c *Conn, r Reason) {
	closed := c.close(r)
	for _, b := range c.binds {
		h.detach(c, b)
	}
	if !closed || r == ReasonRemoved {
		return
	}
	// Соединение закрыто не по воле клиента — молчать об этом нельзя (NFR-13).
	// Прикладной код называется, только когда он есть (4029): у
	// переполнения его нет, и код закрытия транспорта выбирает транспорт.
	attrs := []any{slog.String("tenant", c.tenant), slog.String("reason", r.String())}
	if code := r.Code(); code != 0 {
		attrs = append(attrs, slog.Int("code", int(code)))
	}
	h.log.Warn("соединение закрыто реестром", attrs...)
}

// detach снимает соединение с одного приватного канала, а вместе с членством —
// и его объявления псевдонимов для этого канала. Членства нет (соединение уже
// вытеснено или снято) — снимать нечего: объявление живёт ровно столько же,
// сколько членство, и счётчик не уходит вниз на повторном снятии.
func (h *Hub) detach(c *Conn, b binding) {
	sh := h.shardOf(b.private)
	sh.mu.Lock()
	k := key{tenant: c.tenant, id: b.private}
	list := sh.conns[k]
	i := slices.Index(list, c)
	if i >= 0 {
		list = slices.Delete(list, i, i+1)
		if len(list) == 0 {
			delete(sh.conns, k)
		} else {
			sh.conns[k] = list
		}
	}
	sh.mu.Unlock()

	if i < 0 || len(b.publics) == 0 {
		return
	}
	if h.detachPause != nil {
		h.detachPause()
	}
	for _, pub := range b.publics {
		h.undeclare(c.tenant, pub, b.private)
	}
}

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
