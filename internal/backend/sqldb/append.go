package sqldb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Append сохраняет тело и ссылки на него одной транзакцией: индекс без тела
// или тело без индекса были бы наполовину записанной публикацией.
func (s *Store) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	if msg == nil {
		return errors.New("сообщение не задано")
	}
	// Два тихих выхода, воспроизводящих оригинал: эфемерное сообщение
	// (expiry = 0, FR-28) и публикация без получателей не пишут ничего и не
	// считаются ошибкой — и СУБД для них не нужна вовсе.
	if msg.GetExpiry() == 0 || len(rcpt) == 0 {
		return nil
	}
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	id, err := protocol.MessageIDFromBytes(msg.GetId())
	if err != nil {
		return fmt.Errorf("сообщение пришло без выданного mid: %w", err)
	}
	keys, err := indexKeys(rcpt)
	if err != nil {
		return err
	}

	msg = clampExpiry(msg, s.messageTTLSeconds)
	body, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("кодирование сообщения %s: %w", id, err)
	}
	// Срок жизни отсчитывается от времени, зашитого в mid: это часы
	// хранилища, единственные, по которым согласованы и порядок, и горизонты
	// сборщика мусора (ADR-0002).
	expiresAt := id.Created().Add(time.Duration(msg.GetExpiry()) * time.Second).Unix()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	// Повторная запись того же mid ничего не меняет: mid выдан этому и только
	// этому сообщению, поэтому «уже есть» означает «то же самое тело».
	if _, err := tx.ExecContext(ctx,
		s.d.bind(`INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)`+s.d.ignore("tenant")),
		tenant, id.String(), body, expiresAt,
	); err != nil {
		return fmt.Errorf("запись тела сообщения %s: %w", id, err)
	}
	// Реестр активности — раньше ссылок и в порядке ключа: сборщик мусора
	// берёт блокировки в том же порядке — сначала строку реестра, затем
	// ссылки её канала, — и две транзакции не встречаются крест-накрест
	// (deadlock стоил бы публикации её записи в историю).
	slices.SortFunc(keys, func(a, b indexKey) int {
		return cmp.Or(cmp.Compare(a.publicFlag(), b.publicFlag()), strings.Compare(a.channel, b.channel))
	})
	for _, k := range keys {
		args := []any{tenant, k.publicFlag(), k.channel, id.String()}
		if s.d.repeatsMid {
			args = append(args, id.String())
		}
		if _, err := tx.ExecContext(ctx,
			s.d.bind(`INSERT INTO channel_activity (tenant, public, channel, last_mid) VALUES (?, ?, ?, ?)`+
				s.d.touchChannel), args...); err != nil {
			return fmt.Errorf("отметка активности канала %s: %w", k.channel, err)
		}
	}
	for _, k := range keys {
		// Та же семантика множества, что у ZADD оригинала: повторная запись
		// того же mid не создаёт второй ссылки.
		if _, err := tx.ExecContext(ctx,
			s.d.bind(`INSERT INTO channel_index (tenant, public, channel, mid) VALUES (?, ?, ?, ?)`+
				s.d.ignore("tenant")),
			tenant, k.publicFlag(), k.channel, id.String(),
		); err != nil {
			return fmt.Errorf("запись ссылки на сообщение %s в канал %s: %w", id, k.channel, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("фиксация записи сообщения %s: %w", id, err)
	}
	return nil
}

// indexKey — ключ индекса канала в том виде, в каком он ложится в таблицу.
type indexKey struct {
	public  bool
	channel string
}

// publicFlag — признак пространства в том виде, в каком он лежит в колонке:
// целым, а не булевым, потому что булев тип есть не во всех трёх диалектах.
func (k indexKey) publicFlag() int {
	if k.public {
		return 1
	}
	return 0
}

// indexKeys раскладывает получателей по ключам индекса: приватный ключ — если
// приватная часть есть, публичный — если объявлен публичный псевдоним. Ref без
// единого идентификатора — ошибка вызывающего кода, а не пустая работа.
func indexKeys(rcpt []channel.Ref) ([]indexKey, error) {
	keys := make([]indexKey, 0, len(rcpt))
	for i, r := range rcpt {
		if r.Private.IsZero() && !r.HasPublic {
			return nil, fmt.Errorf("получатель №%d не адресует ни одного канала", i+1)
		}
		if !r.Private.IsZero() {
			keys = append(keys, indexKey{channel: r.Private.Hex()})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, channel: r.Public.Hex()})
		}
	}
	return keys, nil
}

// ttlSeconds переводит горизонт в единицы поля expiry — uint32 секунд.
// Обе границы отобраны явно: длительность шире uint32 по обе стороны, а
// молчаливое переполнение дало бы потолок в несколько секунд вместо суток.
func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}

// clampExpiry ограничивает срок жизни сообщения потолком message_ttl (FR-29).
// Ограниченное значение попадает и в хранимое тело: выдача обязана совпадать с
// тем, что хранилище на самом деле удержит. Исходное сообщение при этом не
// меняется — оно принадлежит вызывающему коду и уходит живым подписчикам.
func clampExpiry(msg *pb.OutgoingMessage, ceiling uint32) *pb.OutgoingMessage {
	if msg.GetExpiry() <= ceiling {
		return msg
	}
	clamped, _ := proto.Clone(msg).(*pb.OutgoingMessage)
	clamped.Expiry = ceiling
	return clamped
}
