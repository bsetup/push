package hub

import (
	"slices"

	"bsetup-push/internal/channel"
)

// Счётчик объявлений под замком псевдонима не даёт старому соединению удалить новое (ADR-0038).

type binding struct {
	private channel.ID
	publics []channel.ID
}

func bindingsOf(refs []channel.Ref) []binding {
	out := make([]binding, 0, len(refs))
	at := make(map[channel.ID]int, len(refs))
	for _, ref := range refs {
		if ref.Private.IsZero() {
			continue
		}
		i, seen := at[ref.Private]
		if !seen {
			i = len(out)
			at[ref.Private] = i
			out = append(out, binding{private: ref.Private})
		}
		if ref.HasPublic && !slices.Contains(out[i].publics, ref.Public) {
			out[i].publics = append(out[i].publics, ref.Public)
		}
	}
	return out
}

type aliasRef struct {
	tenant  string
	public  channel.ID
	private channel.ID
}

func (h *Hub) declare(tenant string, public, private channel.ID) {
	sh := h.shardOf(public)
	sh.mu.Lock()
	sh.declared[aliasRef{tenant: tenant, public: public, private: private}]++
	sh.alias[key{tenant: tenant, id: public}] = private
	sh.mu.Unlock()
}

func (h *Hub) undeclare(tenant string, public, private channel.ID) {
	sh := h.shardOf(public)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	r := aliasRef{tenant: tenant, public: public, private: private}
	if n := sh.declared[r]; n > 1 {
		sh.declared[r] = n - 1
		return
	}
	delete(sh.declared, r)
	k := key{tenant: tenant, id: public}
	if sh.alias[k] == private {
		delete(sh.alias, k)
	}
}

func (h *Hub) undeclareFor(c *Conn, private channel.ID) {
	for _, b := range c.binds {
		if b.private != private {
			continue
		}
		for _, pub := range b.publics {
			h.undeclare(c.tenant, pub, private)
		}
		return
	}
}
