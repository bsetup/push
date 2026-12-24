package push

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"

	"bsetup-push/internal/protocol"
)

func (c *Core) replay(ctx context.Context, seqs *sequences, missed []Envelope) {
	c.peers.thaw()

	batch := make([]Envelope, 0, len(missed))
	dropped := 0
	for _, env := range missed {
		if env.Origin == c.origin {
			// Собственная публикация локальным соединениям уже доставлена
			// (FR-38), см. Consume.
			continue
		}
		// Номера сверяются до сортировки: mid может изменить порядок потока
		// и создать ложные разрывы или повторы (ADR-0080).
		relay, n := c.admit(ctx, seqs, env)
		dropped += n
		if !relay {
			continue
		}
		batch = append(batch, env)
	}
	// Сортировка по mid не даёт курсору long-polling перескочить
	// сообщения других издателей (ADR-0080, п. 3).
	slices.SortStableFunc(batch, func(a, b Envelope) int {
		return cmp.Or(strings.Compare(a.Tenant, b.Tenant), compareMid(a, b))
	})
	for _, env := range batch {
		c.relay(env)
	}
	c.log.LogAttrs(ctx, slog.LevelInfo,
		"подписка на шину восстановлена после разрыва: пропущенное за разрыв дочитано и разослано, "+
			"соединения остаются, кроме снятых разрывом номеров",
		slog.Int("envelopes", len(batch)), slog.Int("connections", dropped))
}

// Неразборчивый mid идёт последним: иначе long-polling может
// вернуть пустой курсор и потерять остаток пачки.
func compareMid(a, b Envelope) int {
	ida, erra := protocol.MessageIDFromBytes(a.Message.GetId())
	idb, errb := protocol.MessageIDFromBytes(b.Message.GetId())
	switch {
	case erra == nil && errb == nil:
		return ida.Compare(idb)
	case erra == nil:
		return -1
	case errb == nil:
		return 1
	}
	return 0
}
