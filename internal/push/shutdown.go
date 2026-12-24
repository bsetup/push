package push

import (
	"context"
	"log/slog"

	"bsetup-push/internal/protocol/pb"
)

// serverRestartBody: params не снят побайтово; клиент его не читает
// (ADR-0007, pull 26.100, connector.js:363-367).
const serverRestartBody = `{"module_id":"pull","command":"SERVER_RESTART","params":{}}`

// BroadcastShutdown идёт через конвейер, чтобы не перескочить mid.
// На шину команда не уходит: остановка одного процесса не должна
// объявлять остановку всего кластера (ADR-0007, ADR-0039).
func (c *Core) BroadcastShutdown(ctx context.Context) int {
	tenants := c.hub.Tenants()
	groups := make([]*group, 0, len(tenants))
	for _, tn := range tenants {
		g := newGroup([]draft{{
			msg: &pb.OutgoingMessage{
				Body: serverRestartBody,
				// После переподключения предупреждение уже устареет.
				Expiry: 0,
				Sender: &pb.Sender{Type: pb.SenderType_BACKEND},
			},
			restart: true,
		}})
		// Предел очереди не должен лишить клиента предупреждения.
		_ = c.enqueue(tn, g, Trusted, false)
		groups = append(groups, g)
	}

	sent := 0
	for i, g := range groups {
		select {
		case <-g.done:
			sent += g.sent
		case <-ctx.Done():
			c.log.Error("предупреждение об остановке не разослано в отведённый срок",
				slog.Int("tenants", len(groups)-i), slog.Any("error", ctx.Err()))
			return sent
		}
	}
	return sent
}
