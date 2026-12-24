package hub

import (
	"maps"
	"slices"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Broadcast не дедуплицирует приватный канал и его псевдоним, как оригинал (routes.md §1.5).
func (h *Hub) Broadcast(tenant string, rcpt []channel.Ref, msg *pb.OutgoingMessage) int {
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

// BroadcastTenant отправляет SERVER_RESTART один раз на соединение (ADR-0007).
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

func (h *Hub) deliver(c *Conn, o *protocol.Outgoing) bool {
	if c.closed() {
		return false
	}
	if !c.reserve(o.Size(), h.bufferBytes) {
		h.overflow(c)
		return false
	}
	c.push(o)
	return true
}

func (h *Hub) overflow(c *Conn) {
	h.metrics.WriterOverflow()
	h.drop(c, ReasonOverflow)
}
