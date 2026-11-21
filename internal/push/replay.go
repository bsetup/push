package push

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"

	"bsetup-push/internal/protocol"
)

// Восстановление подписки на шину с доказанной непрерывностью (ADR-0080):
// драйвер дочитал всё, что другие инстансы опубликовали за разрыв, и отдал
// это пачкой в отметке Resumed. Потерянного нет, и снимать соединения ради
// докачки незачем (ср. resync в peers.go).

// replay разбирает отметку Resumed: размораживает знание о других инстансах
// и рассылает пропущенное за разрыв локальным соединениям.
func (c *Core) replay(ctx context.Context, missed []Envelope) {
	// Чтения реестра снова меняют знание о других инстансах (peers.go).
	c.peers.thaw()

	batch := make([]Envelope, 0, len(missed))
	for _, env := range missed {
		if env.Origin == c.origin {
			// Собственная публикация локальным соединениям уже доставлена
			// (FR-38), см. Consume.
			continue
		}
		batch = append(batch, env)
	}
	// Порядок потока у разных издателей расходится с порядком mid, а
	// long-polling отвечает первым пришедшим: больший mid, пришедший первым,
	// увёл бы курсор клиента за меньшие (ADR-0080, п. 3). Курсор клиента —
	// в пределах арендатора, порядок между арендаторами не важен.
	slices.SortStableFunc(batch, func(a, b Envelope) int {
		return cmp.Or(strings.Compare(a.Tenant, b.Tenant), compareMid(a, b))
	})
	for _, env := range batch {
		c.relay(env)
	}
	c.log.LogAttrs(ctx, slog.LevelInfo,
		"подписка на шину восстановлена после разрыва: пропущенное за разрыв дочитано и разослано, "+
			"соединения не закрываются", slog.Int("envelopes", len(batch)))
}

// compareMid сравнивает конверты по mid сообщения. Неразборчивый mid встаёт
// после всех разборчивых: опрос long-polling, получивший такое сообщение
// первым, ответил бы пустым Last-Message-Id (transport: lastMessageID и
// legacyStream), и клиент потерял бы курсор, а с ним и остаток пачки.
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
