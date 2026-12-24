package push

import (
	"fmt"

	"bsetup-push/internal/protocol"
)

// Проверка тела идёт после лимитов и доверия, чтобы сохранить прежние коды отказов.
func checkBodies(trust Trust, cmds []command) (int, error) {
	notJSON := 0
	for r, cmd := range cmds {
		for i, m := range cmd.messages {
			if protocol.ValidLegacyBody([]byte(m.src.GetBody())) {
				continue
			}
			if trust == Untrusted {
				// Тело клиента не включается в отказ (NFR-22).
				return 0, fmt.Errorf("%w: запрос %d, сообщение %d", ErrBodyNotJSON, r+1, i+1)
			}
			notJSON++
		}
	}
	return notJSON, nil
}

func (p *Plan) NotJSON() int { return p.notJSON }
