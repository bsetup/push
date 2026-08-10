package hub

import (
	"slices"

	"bsetup-push/internal/channel"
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

// BroadcastAll доставляет сообщение всем соединениям реестра и возвращает число
// доставок. Нужна остановке процесса: SERVER_RESTART адресован не каналу, а
// каждому подписчику (ADR-0007).
//
// Считаются соединения, а не каналы: подписчик трёх каналов обязан получить
// команду один раз. Это отличие от Broadcast, где дедупликации нет намеренно —
// там она воспроизводила бы поведение оригинала (docs/compatibility.md §1.5), а
// здесь воспроизводить нечего: своей рассылки «всем» у оригинала не было вовсе.
//
// Сообщение собирается на каждого арендатора своё: mid у них независимы
// (ADR-0002), и build вызывается по разу на арендатора с живыми соединениями.
// Вернувшийся nil означает «этому арендатору сообщения нет» — его соединения
// пропускаются, а рассылка остальным продолжается.
func (h *Hub) BroadcastAll(build func(tenant string) *pb.OutgoingMessage) int {
	msgs := map[string]*pb.OutgoingMessage{}
	seen := map[*Conn]struct{}{}
	sent := 0

	for i := range h.shards {
		sh := &h.shards[i]
		sh.mu.RLock()
		conns := make([]*Conn, 0, len(sh.conns))
		for _, list := range sh.conns {
			conns = append(conns, list...)
		}
		sh.mu.RUnlock()

		// Сборка сообщения и доставка идут вне блокировки шарда: build ходит в
		// хранилище за mid, и держать под ним RLock реестра нельзя (NFR-24).
		for _, c := range conns {
			if _, dup := seen[c]; dup {
				continue
			}
			seen[c] = struct{}{}

			msg, built := msgs[c.tenant]
			if !built {
				msg = build(c.tenant)
				msgs[c.tenant] = msg
			}
			if msg == nil {
				continue
			}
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
		h.metrics.WriterOverflow()
		h.drop(c, ReasonOverflow)
		return false
	}
}
