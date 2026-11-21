package hub

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"bsetup-push/internal/channel"
)

// Учёт соединений: подключение к каналам подписки, снятие и выбытие.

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
		// и вытеснило бы живое. drop закрывает соединение раньше,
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
		// шарда, и его объявления для канала снимаются здесь же: drop, дойдя
		// до него, членства в канале уже не найдёт.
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
// после снятия.
func (h *Hub) drop(c *Conn, r Reason) {
	closed := c.close(r)
	for _, b := range c.binds {
		h.detach(c, b)
	}
	if !closed || r == ReasonRemoved || r == ReasonResync {
		// Снятие по воле клиента — не событие; снятие ради докачки
		// пропущенного на шине касается всех соединений процесса или
		// арендатора разом, и о нём одной записью сообщает приём с шины, а не
		// запись на каждое соединение.
		return
	}
	// Соединение закрыл реестр, а не клиент, и молчать об этом нельзя
	// (NFR-13). Прикладной код называется, только когда он есть (4029): у
	// переполнения его нет, и код закрытия выбирает транспорт.
	//
	// Причину создаёт клиент: перестаёт читать или открывает больше
	// соединений своего канала, чем max_conn_per_channel. Поэтому запись
	// прореживается по причине и арендатору (logrepeat); debug вместо
	// прореживания спрятал бы от эксплуатанта сам факт, что лимит канала
	// достигнут.
	if r == ReasonEvicted {
		h.metrics.ConnectionEvicted()
	}
	attrs := []slog.Attr{slog.String("tenant", c.tenant), slog.String("reason", r.String())}
	if code := r.Code(); code != 0 {
		attrs = append(attrs, slog.Int("code", int(code)))
	}
	// Контекст записи — фоновый, а не запроса, из которого пришёл вызов:
	// событие принадлежит реестру. Вытесняется чужое соединение, а
	// переполнение случается в рассылке конвейера или шины, где запроса нет.
	// Обработчики журнала процесса контекст не читают (internal/app/logger.go).
	h.repeats.Log(context.Background(), h.log, slog.LevelWarn, fmt.Sprintf("drop/%d/%s", r, c.tenant),
		"соединение закрыто реестром", attrs...)
}

// detach снимает соединение с одного приватного канала, а вместе с членством —
// и его объявления псевдонимов для этого канала. Членства нет (соединение уже
// вытеснено или снято) — снимать нечего: объявление живёт столько же,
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

// Resync снимает с учёта все соединения процесса причиной ReasonResync и
// возвращает их число. Зовёт его приём с шины, когда подписка на неё
// восстановилась после разрыва и соединения нужно снять (см. peers.go в
// internal/push, ADR-0044).
func (h *Hub) Resync() int {
	return h.resyncWhere(func(string) bool { return true })
}

// ResyncTenant — то же, что Resync, но только для соединений арендатора
// tenant: издатель потерял конверты этого арендатора, и докачать их нужно
// только его клиентам (sequence.go в internal/push, ADR-0080). Соединения
// остальных арендаторов не трогаются.
func (h *Hub) ResyncTenant(tenant string) int {
	return h.resyncWhere(func(t string) bool { return t == tenant })
}

// resyncWhere снимает причиной ReasonResync соединения арендаторов, которых
// принимает match, — каждое один раз, сколько бы каналов у него ни было, — и
// возвращает их число.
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
	// Снятие — вне блокировок шардов: соединение снимается со всех своих
	// каналов, а они лежат в разных шардах.
	dropped := 0
	for _, c := range all {
		if !c.closed() {
			h.drop(c, ReasonResync)
			dropped++
		}
	}
	return dropped
}
