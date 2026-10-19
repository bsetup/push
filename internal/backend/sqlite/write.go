package sqlite

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// nextIDStatement — вся выдача mid одним выражением, поэтому она атомарна без
// явной транзакции: SQLite выполняет одиночный INSERT ... ON CONFLICT в
// собственной транзакции. max(last_sec, :now) — та самая защита от перевода
// часов назад: секундная часть замирает на предыдущем максимуме, а
// монотонность держит счётчик (ADR-0002, FR-32).
const nextIDStatement = `
	INSERT INTO counters (tenant, last_sec, counter) VALUES (?, ?, 1)
	ON CONFLICT (tenant) DO UPDATE SET
		last_sec = max(counters.last_sec, excluded.last_sec),
		counter  = counters.counter + 1
	RETURNING last_sec, counter`

// NextID выдаёт очередной идентификатор арендатора (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	release, err := s.write(ctx)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	defer release()

	var (
		sec     int64
		counter int64
	)
	if err = s.db.QueryRowContext(ctx, nextIDStatement, tenant, s.now().Unix()).Scan(&sec, &counter); err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	if counter < 0 {
		return protocol.MessageID{}, fmt.Errorf("счётчик арендатора %q испорчен: %d", tenant, counter)
	}

	id, err := protocol.NewMessageID(time.Unix(sec, 0), uint64(counter))
	if err != nil {
		// Счётчик арендатора исчерпан. Испорченный mid хуже отказа: он сломал
		// бы докачку у всех клиентов арендатора разом, поэтому отказываем
		// явно и счётчик не откатываем — следующая попытка обязана упереться
		// в тот же предел.
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return id, nil
}

// Append сохраняет тело и ссылки на него одной транзакцией: индекс без тела
// или тело без индекса были бы наполовину записанной публикацией.
func (s *Store) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	ctx, cancel := s.op(ctx)
	defer cancel()

	if msg == nil {
		return errors.New("сообщение не задано")
	}
	// Два тихих выхода, воспроизводящих оригинал: эфемерное сообщение
	// (expiry = 0, FR-28) и публикация без получателей не пишут ничего и не
	// считаются ошибкой.
	if msg.GetExpiry() == 0 || len(rcpt) == 0 {
		return nil
	}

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

	release, err := s.write(ctx)
	if err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	defer release()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (tenant, mid) DO UPDATE SET body = excluded.body, expires_at = excluded.expires_at`,
		tenant, id.String(), body, expiresAt,
	); err != nil {
		return fmt.Errorf("запись тела сообщения %s: %w", id, err)
	}
	for _, k := range keys {
		// OR IGNORE — та же семантика множества, что у ZADD оригинала:
		// повторная запись того же mid не создаёт второй ссылки.
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO channel_index (tenant, public, channel, mid) VALUES (?, ?, ?, ?)`,
			tenant, k.public, k.channel, id.String(),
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
