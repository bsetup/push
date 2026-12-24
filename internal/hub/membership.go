package hub

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"bsetup-push/internal/channel"
)

// Add применяет maxPerChannel только к публичным каналам; ноль отключает предел (FR-35).
func (h *Hub) Add(tenant string, refs []channel.Ref, maxPerChannel int) *Conn {
	c := &Conn{
		tenant: tenant,
		refs:   slices.Clone(refs),
		ready:  make(chan struct{}, 1),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.binds = bindingsOf(c.refs)

	var evicted []*Conn
	for _, b := range c.binds {
		if victim := h.attach(c, b, maxPerChannel); victim != nil {
			evicted = append(evicted, victim)
		}
	}

	// drop снимает соединение и с других шардов, поэтому вызывается вне блокировки.
	for _, victim := range evicted {
		h.drop(victim, ReasonEvicted)
	}
	return c
}

// Псевдонимы объявляются до членства, чтобы снятие не опередило учёт (ADR-0038).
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
		// drop закрывает соединение до снятия членства; закрытое не добавляется и его объявление снимается.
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
		// drop уже не найдёт снятое здесь членство, поэтому его объявления снимаются сразу.
		h.undeclareFor(victim, b.private)
	}
	return victim
}

func (h *Hub) Remove(c *Conn) { h.drop(c, ReasonRemoved) }

func (h *Hub) drop(c *Conn, r Reason) {
	closed := c.close(r)
	for _, b := range c.binds {
		h.detach(c, b)
	}
	if !closed || r == ReasonRemoved || r == ReasonResync {
		// О массовом Resync пишет приём шины, а не каждое соединение.
		return
	}
	// Отказы создаёт клиент; logrepeat ограничивает записи по причине и арендатору.
	if r == ReasonEvicted {
		h.metrics.ConnectionEvicted()
	}
	attrs := []slog.Attr{slog.String("tenant", c.tenant), slog.String("reason", r.String())}
	if code := r.Code(); code != 0 {
		attrs = append(attrs, slog.Int("code", int(code)))
	}
	h.repeats.Log(context.Background(), h.log, slog.LevelWarn, fmt.Sprintf("drop/%d/%s", r, c.tenant),
		"соединение закрыто реестром", attrs...)
}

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

func (h *Hub) Resync() int {
	return h.resyncWhere(func(string) bool { return true })
}

func (h *Hub) ResyncTenant(tenant string) int {
	return h.resyncWhere(func(t string) bool { return t == tenant })
}

func (h *Hub) resyncWhere(match func(tenant string) bool) int {
	var all []*Conn
	seen := map[*Conn]struct{}{}
	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		for k, list := range sh.conns {
			if !match(k.tenant) {
				continue
			}
			for _, c := range list {
				if _, dup := seen[c]; !dup {
					seen[c] = struct{}{}
					all = append(all, c)
				}
			}
		}
		sh.mu.RUnlock()
	}
	dropped := 0
	for _, c := range all {
		if !c.closed() {
			h.drop(c, ReasonResync)
			dropped++
		}
	}
	return dropped
}
