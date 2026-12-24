package memory

import (
	"context"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type row struct {
	id        protocol.MessageID
	body      []byte
	expiresAt time.Time
	keys      []indexKey
}

// Проверки и кодирование до изменения обеспечивают атомарный отказ партии.
func (s *Store) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(drafts) == 0 {
		return nil, nil
	}
	keys := make([][]indexKey, len(drafts))
	for i, d := range drafts {
		if d.Message == nil {
			return nil, fmt.Errorf("черновик №%d партии без сообщения", i+1)
		}
		k, err := indexKeys(d.Rcpt)
		if err != nil {
			return nil, fmt.Errorf("черновик №%d партии: %w", i+1, err)
		}
		keys[i] = k
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.tenantLocked(tenant)
	sec := s.second(td)
	ids, err := protocol.IssueRange(
		sec,
		int64(td.counter)+1, //nolint:gosec // счётчик не больше шестнадцати цифр
		len(drafts),
	)
	if err != nil {
		return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	rows := make([]row, 0, len(drafts))
	for i, d := range drafts {
		// Без срока или получателей сообщение получает mid, но не попадает в историю.
		if d.Message.GetExpiry() == 0 || len(keys[i]) == 0 {
			continue
		}
		r, err := s.encode(ids[i], d.Message)
		if err != nil {
			return nil, err
		}
		r.keys = keys[i]
		rows = append(rows, r)
	}

	td.lastSec = sec
	td.counter += uint64(len(drafts))
	for _, r := range rows {
		td.msgs[r.id] = stored{body: r.body, expiresAt: r.expiresAt}
		for _, k := range r.keys {
			td.index[k] = insert(td.index[k], r.id)
		}
	}
	return ids, nil
}

// Новому счётчику нужна следующая секунда, чтобы пережить очистку истории.
// Вызывается под mu.
func (s *Store) second(td *tenantData) int64 {
	now := s.now().Unix()
	sec := max(now, td.lastSec)
	if td.counter == 0 {
		sec = max(sec, now+1)
	}
	return sec
}

func (s *Store) encode(id protocol.MessageID, msg *pb.OutgoingMessage) (row, error) {
	expiry := min(msg.GetExpiry(), s.messageTTLSeconds)
	body, err := protocol.EncodeIssued(id, msg, expiry)
	if err != nil {
		return row{}, err
	}
	return row{id: id, body: body, expiresAt: id.Created().Add(time.Duration(expiry) * time.Second)}, nil
}
