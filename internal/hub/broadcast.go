package hub

import (
	"maps"
	"slices"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Доставка сообщений соединениям реестра. Вынесено из hub.go по сущности, а не
// по слою: учёт соединений и рассылка по ним — разные заботы, и растить один
// файл сверх ~250 строк незачем (NFR-03).

// Broadcast доставляет сообщение локальным соединениям всех получателей и
// возвращает число доставок. Список получателей копируется под RLock, а
// передача идёт уже вне блокировки (NFR-24).
//
// Дедупликации нет: сообщение, адресованное и приватному каналу, и его
// псевдониму, придёт соединению дважды — так же, как дважды приходит в
// докачке (docs/compatibility.md §1.5). Это воспроизведение, а не недосмотр.
func (h *Hub) Broadcast(tenant string, rcpt []channel.Ref, msg *pb.OutgoingMessage) int {
	// Одно исходящее на рассылку: кадр кодируется в нём один раз и делится
	// между всеми получателями (П7-02).
	o := protocol.NewOutgoing(msg)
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
			if h.deliver(c, o) {
				sent++
			}
		}
	}
	return sent
}

// Tenants — арендаторы, у которых в реестре есть хоть одно соединение, по
// возрастанию. Нужен остановке процесса: SERVER_RESTART каждому арендатору
// выдаёт mid его собственный конвейер (ADR-0002, ADR-0039).
func (h *Hub) Tenants() []string {
	seen := map[string]struct{}{}
	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		for k := range sh.conns {
			seen[k.tenant] = struct{}{}
		}
		sh.mu.RUnlock()
	}
	return slices.Sorted(maps.Keys(seen))
}

// BroadcastTenant доставляет сообщение каждому соединению арендатора и
// возвращает число доставок. Нужна остановке процесса: SERVER_RESTART адресован
// не каналу, а каждому подписчику (ADR-0007).
//
// Считаются соединения, а не каналы: подписчик трёх каналов обязан получить
// команду один раз. Это отличие от Broadcast, где дедупликации нет намеренно —
// там она воспроизводила бы поведение оригинала (docs/compatibility.md §1.5), а
// здесь воспроизводить нечего: своей рассылки «всем» у оригинала не было вовсе.
func (h *Hub) BroadcastTenant(tenant string, msg *pb.OutgoingMessage) int {
	o := protocol.NewOutgoing(msg)
	seen := map[*Conn]struct{}{}
	sent := 0

	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		var conns []*Conn
		for k, list := range sh.conns {
			if k.tenant != tenant {
				continue
			}
			conns = append(conns, list...)
		}
		sh.mu.RUnlock()

		// Доставка — вне блокировки шарда, как и у Broadcast (NFR-24).
		for _, c := range conns {
			if _, dup := seen[c]; dup {
				continue
			}
			seen[c] = struct{}{}
			if h.deliver(c, o) {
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

// deliver кладёт сообщение в буфер соединения. Переполнение — по числу мест
// или по байтам — закрывает соединение вместо неограниченного роста памяти:
// клиент переподключится и докачает пропущенное по mid (ADR-0005, ADR-0043).
func (h *Hub) deliver(c *Conn, o *protocol.Outgoing) bool {
	if c.closed() {
		return false
	}
	if !c.reserve(o.Size(), h.bufferBytes) {
		h.overflow(c)
		return false
	}
	select {
	case c.out <- o:
		return true
	default:
		c.Release(o)
		h.overflow(c)
		return false
	}
}

// overflow закрывает соединение, чей буфер писателя переполнен.
func (h *Hub) overflow(c *Conn) {
	h.metrics.WriterOverflow()
	h.drop(c, ReasonOverflow)
}
