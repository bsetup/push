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
	"slices"
	"sync"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

// shardCount — число шардов реестра. Идентификаторы каналов порождаются как
// md5, поэтому старший байт распределён равномерно и годится в номер шарда
// без дополнительного хеширования.
const shardCount = 256

// defaultBuffer — размер буфера писателя на соединение. Ключа конфигурации у
// него нет сознательно: значение задаёт не эксплуатант, а компромисс между
// памятью процесса и терпимостью к всплеску рассылки, и менять его без
// измерения не на чем (ADR-0005).
const defaultBuffer = 64

// Options — параметры реестра. Буфер вынесен в опции ради тестов: проверить
// переполнение на боевом значении означало бы гонять шестьдесят четыре
// сообщения ради одного утверждения.
type Options struct {
	Buffer int
	Logger *slog.Logger
}

// Hub — реестр соединений.
type Hub struct {
	shards [shardCount]shard
	buffer int
	log    *slog.Logger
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
// порядок — это его единственный источник (FR-35).
type shard struct {
	mu    sync.RWMutex
	conns map[key][]*Conn
	alias map[key]channel.ID
}

func New(o Options) *Hub {
	h := &Hub{buffer: o.Buffer, log: o.Logger}
	if h.buffer <= 0 {
		h.buffer = defaultBuffer
	}
	if h.log == nil {
		h.log = slog.Default()
	}
	for i := range h.shards {
		h.shards[i].conns = map[key][]*Conn{}
		h.shards[i].alias = map[key]channel.ID{}
	}
	return h
}

// Add регистрирует соединение по всем каналам подписки и возвращает его.
// maxPerChannel — лимит связей канала: проверяется только у каналов с
// публичной частью, и при превышении самая старая связь закрывается, а новое
// соединение принимается всегда (FR-35). Нулевой лимит означает «не
// проверять».
func (h *Hub) Add(tenant string, refs []channel.Ref, maxPerChannel int) *Conn {
	c := &Conn{
		tenant: tenant,
		refs:   slices.Clone(refs),
		out:    make(chan *pb.OutgoingMessage, h.buffer),
		done:   make(chan struct{}),
	}

	var evicted []*Conn
	for _, ref := range c.refs {
		if ref.Private.IsZero() {
			// Подписка без приватной части невозможна: публичный
			// идентификатор — псевдоним, транслировать его не во что.
			continue
		}
		if victim := h.attach(c, ref, maxPerChannel); victim != nil {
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

// attach регистрирует соединение на одном канале подписки и возвращает
// вытесненное лимитом соединение, если оно нашлось.
func (h *Hub) attach(c *Conn, ref channel.Ref, maxPerChannel int) *Conn {
	var victim *Conn

	sh := h.shardOf(ref.Private)
	sh.mu.Lock()
	k := key{tenant: c.tenant, id: ref.Private}
	list := sh.conns[k]
	list = append(list, c)
	if ref.HasPublic && maxPerChannel > 0 && len(list) > maxPerChannel {
		victim = list[0]
		list = slices.Delete(list, 0, 1)
	}
	sh.conns[k] = list
	sh.mu.Unlock()

	if ref.HasPublic {
		ash := h.shardOf(ref.Public)
		ash.mu.Lock()
		ash.alias[key{tenant: c.tenant, id: ref.Public}] = ref.Private
		ash.mu.Unlock()
	}
	return victim
}

// Remove снимает соединение с учёта: клиент ушёл или запрос завершился.
func (h *Hub) Remove(c *Conn) { h.drop(c, ReasonRemoved) }

// drop снимает соединение со всех его каналов и закрывает его причиной r.
// Повторный вызов безвреден: причину сохраняет первый.
func (h *Hub) drop(c *Conn, r Reason) {
	for _, ref := range c.refs {
		if ref.Private.IsZero() {
			continue
		}
		h.detach(c, ref)
	}
	if !c.close(r) || r == ReasonRemoved {
		return
	}
	// Соединение закрыто не по воле клиента — молчать об этом нельзя (NFR-13).
	h.log.Warn("соединение закрыто реестром",
		slog.String("tenant", c.tenant),
		slog.String("reason", r.String()),
		slog.Int("code", int(r.Code())))
}

// detach снимает соединение с одного канала и освобождает запись карты
// трансляции, если канал остался без подписчиков.
func (h *Hub) detach(c *Conn, ref channel.Ref) {
	sh := h.shardOf(ref.Private)
	sh.mu.Lock()
	k := key{tenant: c.tenant, id: ref.Private}
	list := sh.conns[k]
	if i := slices.Index(list, c); i >= 0 {
		list = slices.Delete(list, i, i+1)
	}
	empty := len(list) == 0
	if empty {
		delete(sh.conns, k)
	} else {
		sh.conns[k] = list
	}
	sh.mu.Unlock()

	if !ref.HasPublic || !empty {
		return
	}
	ak := key{tenant: c.tenant, id: ref.Public}
	ash := h.shardOf(ref.Public)
	ash.mu.Lock()
	// Псевдоним мог быть переназначен другим соединением на другой приватный
	// канал — тогда он не наш, и трогать его нельзя.
	if ash.alias[ak] == ref.Private {
		delete(ash.alias, ak)
	}
	ash.mu.Unlock()
}

// Broadcast доставляет сообщение локальным соединениям всех получателей и
// возвращает число доставок. Список получателей копируется под RLock, а
// передача идёт уже вне блокировки (NFR-24).
//
// Дедупликации нет: сообщение, адресованное и приватному каналу, и его
// псевдониму, придёт соединению дважды — так же, как дважды приходит в
// докачке (docs/compatibility.md §1.5). Это воспроизведение, а не недосмотр.
func (h *Hub) Broadcast(tenant string, rcpt []channel.Ref, msg *pb.OutgoingMessage) int {
	sent := 0
	for _, ref := range rcpt {
		id, ok := h.target(tenant, ref)
		if !ok {
			continue
		}

		sh := h.shardOf(id)
		sh.mu.RLock()
		list := slices.Clone(sh.conns[key{tenant: tenant, id: id}])
		sh.mu.RUnlock()

		for _, c := range list {
			if h.deliver(c, msg) {
				sent++
			}
		}
	}
	return sent
}

// target — приватный канал получателя. Публичный идентификатор переводится по
// карте трансляции: сообщение доходит до соединений того приватного канала,
// псевдонимом которого он объявлен.
func (h *Hub) target(tenant string, ref channel.Ref) (channel.ID, bool) {
	if !ref.Private.IsZero() {
		return ref.Private, true
	}
	if !ref.HasPublic {
		return channel.ID{}, false
	}
	sh := h.shardOf(ref.Public)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	id, ok := sh.alias[key{tenant: tenant, id: ref.Public}]
	return id, ok
}

// deliver кладёт сообщение в буфер соединения. Переполнение закрывает
// соединение вместо неограниченного роста памяти: клиент переподключится и
// докачает пропущенное по mid (ADR-0005).
func (h *Hub) deliver(c *Conn, msg *pb.OutgoingMessage) bool {
	select {
	case <-c.done:
		return false
	default:
	}

	select {
	case c.out <- msg:
		return true
	default:
		h.drop(c, ReasonOverflow)
		return false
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
