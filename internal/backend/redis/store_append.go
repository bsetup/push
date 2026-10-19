package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	goredis "github.com/redis/go-redis/v9"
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
	// считаются ошибкой — и Redis для них не нужен вовсе.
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
	expiresAt := id.Created().Add(time.Duration(msg.GetExpiry()) * time.Second)
	now := s.now()

	bodyKey := s.bodyKey(tenant, id.String())
	pipe := s.client.TxPipeline()
	pipe.Set(ctx, bodyKey, body, janitorTTL(expiresAt.Sub(now)))
	// Реестр тел ведётся сроком в счёте, а не поиском по образцу: сборщику
	// мусора нужно найти протухшее по своим часам, а не по часам Redis, и
	// SCAN по инстансу, общему с шиной и присутствием, обходил бы всё
	// пространство ключей на каждый проход.
	pipe.ZAdd(ctx, s.bodyRegistryKey(), goredis.Z{Score: float64(expiresAt.Unix()), Member: bodyKey})
	for _, k := range keys {
		indexKey := s.indexKey(tenant, k)
		// Множество, а не список: повторная запись того же mid не создаёт
		// второй ссылки — та же семантика, что у ZADD оригинала. Ранг у всех
		// членов нулевой, порядок задаёт сам mid, поэтому выборка идёт
		// лексикографически (ZREVRANGEBYLEX), как и у оригинала.
		pipe.ZAdd(ctx, indexKey, goredis.Z{Score: 0, Member: id.String()})
		// TTL индекса продлевается активностью (ADR-0008) — в отличие от
		// оригинала, который его не продлевал и раз в сутки терял историю
		// активного канала разом.
		pipe.Expire(ctx, indexKey, s.channelTTL)
		pipe.ZAdd(ctx, s.channelRegistryKey(), goredis.Z{Score: float64(now.Unix()), Member: indexKey})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	return nil
}

// indexKey — ключ индекса канала в том виде, в каком он ложится в имя ключа
// Redis. Пространства приватных и публичных идентификаторов независимы: это
// channel:messages: и pubchannel:messages: оригинала, где одни и те же 16 байт
// дают разные ключи.
type indexKey struct {
	public bool
	id     channel.ID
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
			keys = append(keys, indexKey{id: r.Private})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, id: r.Public})
		}
	}
	return keys, nil
}

// counterKey — счётчик и последняя выданная секунда арендатора.
func (s *Store) counterKey(tenant string) string { return s.prefix + ":mid:" + tenant }

// bodyKey — тело одного сообщения. Арендатор стоит последним по той же
// причине, что и в ключе метки присутствия: всё перед ним фиксированной длины,
// поэтому идентификаторы арендаторов не могут склеиться в один ключ (FR-43).
func (s *Store) bodyKey(tenant, mid string) string {
	return s.prefix + ":msg:" + mid + ":" + tenant
}

// indexKey — индекс канала: ссылки на сообщения, адресованные ему.
func (s *Store) indexKey(tenant string, k indexKey) string {
	kind := privateMark
	if k.public {
		kind = publicMark
	}
	return s.prefix + ":idx:" + string(kind) + ":" + k.id.String() + ":" + tenant
}

// bodyRegistryKey — реестр тел для сборщика мусора: ключ тела со сроком в
// ранге.
func (s *Store) bodyRegistryKey() string { return s.prefix + ":gc:msg" }

// channelRegistryKey — реестр индексов каналов: ключ индекса со временем
// последней записи в ранге.
func (s *Store) channelRegistryKey() string { return s.prefix + ":gc:idx" }

// janitorTTL — срок ключа для уборщика Redis. Судит о протухании не он, а часы
// драйвера, поэтому точность здесь не нужна; нужна только гарантия, что ключ
// не переживёт процесс, который забыл про сборку мусора. Неположительный срок
// Redis не принимает вовсе, а сообщение, протухшее уже к моменту записи,
// хранилище всё равно обязано принять — его отфильтрует выдача.
func janitorTTL(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Second
	}
	return d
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
