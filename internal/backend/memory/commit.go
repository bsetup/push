package memory

import (
	"context"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// row — сообщение партии в том виде, в каком оно ляжет в историю.
type row struct {
	id        protocol.MessageID
	body      []byte
	expiresAt time.Time
	keys      []indexKey
}

// Commit выдаёт партии последовательные mid и записывает её сообщения одной
// операцией под общим мьютексом: читатель видит партию целиком или не видит
// её (ADR-0040, контракт push.Store.Commit). Всё, что может отказать (разбор
// получателей, выдача mid и кодирование тел), делается до первого изменения,
// поэтому отказ не сдвигает счётчик и не оставляет записей.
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
	// Исчерпание счётчика (ADR-0020) — отказ: партия не фиксируется, счётчик
	// не сдвигается, и следующая попытка упрётся в тот же предел.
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
		// Без срока (FR-28) или без получателей сообщение получает mid, а в
		// историю не попадает.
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

// second — секунда mid партии (FR-32, см. push.Store.Commit). Секундная часть
// замирает на предыдущем максимуме, и перевод часов назад не даёт mid меньше
// выданного. Свежий счётчик заводится на секунду вперёд: хранилище, очищенное
// в ту же секунду, что и последняя выдача, иначе выдало бы mid меньше уже
// разосланных курсоров. Вызывается только под mu.
func (s *Store) second(td *tenantData) int64 {
	now := s.now().Unix()
	sec := max(now, td.lastSec)
	if td.counter == 0 {
		sec = max(sec, now+1)
	}
	return sec
}

// encode — строка истории: сообщение в проводном виде с выданным mid и срок,
// срезанный потолком message_ttl (FR-29) и отсчитанный от секунд mid.
func (s *Store) encode(id protocol.MessageID, msg *pb.OutgoingMessage) (row, error) {
	expiry := min(msg.GetExpiry(), s.messageTTLSeconds)
	body, err := protocol.EncodeIssued(id, msg, expiry)
	if err != nil {
		return row{}, err
	}
	return row{id: id, body: body, expiresAt: id.Created().Add(time.Duration(expiry) * time.Second)}, nil
}
