package memory

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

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
// вовсе (ADR-0040). Всё, что может отказать, — разбор получателей, выдача mid
// и кодирование тел — делается до первого изменения, поэтому отказ не сдвигает
// счётчик и не оставляет записей. Сообщения без срока (FR-28) и без
// получателей mid получают, а в историю не попадают — как у оригинала.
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
	ids := make([]protocol.MessageID, len(drafts))
	rows := make([]row, 0, len(drafts))
	next := td.counter
	for i, d := range drafts {
		next++
		id, err := protocol.NewMessageID(time.Unix(sec, 0), next)
		if err != nil {
			// Счётчик арендатора исчерпан (ADR-0020). Партия не фиксируется
			// вовсе: счётчик не сдвигается, и следующая попытка упрётся в тот
			// же предел, а не выдаст испорченный mid.
			return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		ids[i] = id
		if d.Message.GetExpiry() == 0 || len(keys[i]) == 0 {
			continue
		}
		r, err := s.encode(id, d.Message)
		if err != nil {
			return nil, err
		}
		r.keys = keys[i]
		rows = append(rows, r)
	}

	td.lastSec = sec
	td.counter = next
	for _, r := range rows {
		td.msgs[r.id] = stored{body: r.body, expiresAt: r.expiresAt}
		for _, k := range r.keys {
			td.index[k] = insert(td.index[k], r.id)
		}
	}
	return ids, nil
}

// second — секунда mid партии. Перевод часов назад не даёт значения меньше
// уже выданного: секундная часть замирает на предыдущем максимуме (FR-32).
// Свежий счётчик заводится на секунду вперёд: хранилище, очищенное в ту же
// секунду, что и последняя выдача, иначе выдало бы mid меньше уже разосланных
// курсоров (П5-06). Вызывается только под mu.
func (s *Store) second(td *tenantData) int64 {
	now := s.now().Unix()
	sec := max(now, td.lastSec)
	if td.counter == 0 {
		sec = max(sec, now+1)
	}
	return sec
}

// encode — хранимое представление сообщения: свой mid, секунды mid в created
// (других часов у сообщения нет, ADR-0002) и срок, срезанный потолком
// message_ttl (FR-29). Срок жизни отсчитывается от времени, зашитого в mid.
func (s *Store) encode(id protocol.MessageID, msg *pb.OutgoingMessage) (row, error) {
	expiry := min(msg.GetExpiry(), s.messageTTLSeconds)
	body, err := proto.Marshal(&pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    msg.GetBody(),
		Expiry:  expiry,
		Created: uint32(id.Created().Unix()), //nolint:gosec // секунды mid помещаются в uint32 до 2106 года, как и fixed32 схемы
		Sender:  msg.GetSender(),
	})
	if err != nil {
		return row{}, fmt.Errorf("кодирование сообщения %s: %w", id, err)
	}
	return row{id: id, body: body, expiresAt: id.Created().Add(time.Duration(expiry) * time.Second)}, nil
}
