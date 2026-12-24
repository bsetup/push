package hub

import (
	"slices"

	"bsetup-push/internal/channel"
)

// Псевдонимы публичных каналов (site/content/docs/architecture/delivery.md §7.2, ADR-0038). Публичный
// идентификатор U транслируется в приватный P по карте alias шарда U, а
// запись карты живёт, пока её объявляет хоть одно соединение: счётчик
// объявлений ведётся по ключу (U, P) под той же блокировкой шарда U, что и
// сама карта. Решение «удалять ли псевдоним» не зависит от шага списка
// соединений, идущего под другой блокировкой, поэтому снятие старого
// соединения пары не уносит псевдоним, только что записанный новым.
//
// В карте одна запись на U, и последний объявивший побеждает, как
// pubChannels.set оригинала (adapter.js:55-58): U, объявленный для двух
// разных приватных каналов, доходит до того, который объявлен позже, и
// исчезает, когда снято последнее объявление этого канала.

// binding — участие соединения в одном приватном канале: одно членство в
// списке соединений канала и псевдонимы, объявленные для него.
type binding struct {
	private channel.ID
	publics []channel.ID
}

// bindingsOf сводит каналы подписки к участиям по приватному каналу, в порядке
// первого появления. Элемент без приватной части пропускается: подписка на
// голый публичный идентификатор невозможна — транслировать его не во что.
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

// aliasRef — ключ счётчика объявлений: псевдоним public арендатора tenant,
// объявленный для приватного канала private.
type aliasRef struct {
	tenant  string
	public  channel.ID
	private channel.ID
}

// declare учитывает объявление псевдонима и направляет его на private.
func (h *Hub) declare(tenant string, public, private channel.ID) {
	sh := h.shardOf(public)
	sh.mu.Lock()
	sh.declared[aliasRef{tenant: tenant, public: public, private: private}]++
	sh.alias[key{tenant: tenant, id: public}] = private
	sh.mu.Unlock()
}

// undeclare снимает одно объявление. Последнее снятое объявление (U, P)
// удаляет запись карты, если она всё ещё ведёт в P: переназначенный позже на
// другой приватный канал псевдоним принадлежит уже не этому каналу.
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

// undeclareFor снимает объявления соединения c для приватного канала private:
// его членство в канале снято вытеснением.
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
