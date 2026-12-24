package redis

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Формат конверта шины — наш собственный: схема межпроцессной шины оригинала
// во внешний контракт не входит (site/content/docs/compatibility/formats.md §7.3, ADR-0024).
// Кодирование — правила protobuf, записанные руками через protowire, а не
// сгенерированные из .proto: каталог api/proto — дословная копия схемы
// оригинала, и собственному сообщению там не место.
//
// Номера полей конверта.
const (
	fieldOrigin  protowire.Number = 1
	fieldTenant  protowire.Number = 2
	fieldRcpt    protowire.Number = 3
	fieldMessage protowire.Number = 4
	fieldSeq     protowire.Number = 5
)

// refSize — получатель на проводе: 16 байт приватной части, 16 публичной и
// байт признака наличия публичной. Признак обязателен отдельным байтом:
// идентификатор из одних нулей — законное значение поля, и «пусто» от него
// длиной не отличить.
const refSize = 2*len(channel.ID{}) + 1

// encodeEnvelope собирает конверт для отправки на шину. Отказ возможен только
// в одном случае: тело сообщения — некорректный UTF-8. Поле body схемы
// объявлено как string, а тело публикации приходит сырыми байтами запроса.
func encodeEnvelope(env push.Envelope) ([]byte, error) {
	body, err := proto.Marshal(env.Message)
	if err != nil {
		return nil, fmt.Errorf("кодирование сообщения конверта: %w", err)
	}

	raw := make([]byte, 0, len(body)+len(env.Rcpt)*(refSize+2)+len(env.Origin)+len(env.Tenant)+16)
	raw = protowire.AppendTag(raw, fieldOrigin, protowire.BytesType)
	raw = protowire.AppendString(raw, env.Origin)
	raw = protowire.AppendTag(raw, fieldTenant, protowire.BytesType)
	raw = protowire.AppendString(raw, env.Tenant)
	for _, ref := range env.Rcpt {
		var packed [refSize]byte
		copy(packed[:len(channel.ID{})], ref.Private[:])
		copy(packed[len(channel.ID{}):2*len(channel.ID{})], ref.Public[:])
		if ref.HasPublic {
			packed[refSize-1] = 1
		}
		raw = protowire.AppendTag(raw, fieldRcpt, protowire.BytesType)
		raw = protowire.AppendBytes(raw, packed[:])
	}
	raw = protowire.AppendTag(raw, fieldMessage, protowire.BytesType)
	raw = protowire.AppendBytes(raw, body)
	if env.Seq != 0 {
		// Ноль — «номера нет» (push.Envelope.Seq) и, как у protobuf, не
		// пишется: конверт без номера остаётся байт в байт прежним.
		raw = protowire.AppendTag(raw, fieldSeq, protowire.VarintType)
		raw = protowire.AppendVarint(raw, env.Seq)
	}
	return raw, nil
}

// decodeEnvelope разбирает конверт, пришедший с шины. Поле с неизвестным
// номером пропускается: расширять формат придётся раньше, чем обновится
// последний инстанс кластера, и старый приёмник обязан пережить новое поле.
func decodeEnvelope(raw []byte) (push.Envelope, error) {
	var (
		env        push.Envelope
		body       []byte
		hasMessage bool
	)

	for len(raw) > 0 {
		num, typ, taken := protowire.ConsumeTag(raw)
		if taken < 0 {
			return push.Envelope{}, fmt.Errorf("разбор конверта: %w", protowire.ParseError(taken))
		}
		raw = raw[taken:]

		switch {
		case num == fieldOrigin && typ == protowire.BytesType:
			env.Origin, taken = protowire.ConsumeString(raw)
		case num == fieldTenant && typ == protowire.BytesType:
			env.Tenant, taken = protowire.ConsumeString(raw)
		case num == fieldRcpt && typ == protowire.BytesType:
			var packed []byte
			packed, taken = protowire.ConsumeBytes(raw)
			if taken >= 0 {
				ref, err := decodeRef(packed)
				if err != nil {
					return push.Envelope{}, err
				}
				env.Rcpt = append(env.Rcpt, ref)
			}
		case num == fieldMessage && typ == protowire.BytesType:
			body, taken = protowire.ConsumeBytes(raw)
			hasMessage = true
		case num == fieldSeq && typ == protowire.VarintType:
			env.Seq, taken = protowire.ConsumeVarint(raw)
		default:
			taken = protowire.ConsumeFieldValue(num, typ, raw)
		}
		if taken < 0 {
			return push.Envelope{}, fmt.Errorf("разбор поля %d конверта: %w", num, protowire.ParseError(taken))
		}
		raw = raw[taken:]
	}

	if !hasMessage {
		// Приёмник разослал бы соединениям пустоту, и клиент увидел бы
		// сообщение без тела и без mid — молчаливая порча вместо отказа.
		return push.Envelope{}, errors.New("разбор конверта: сообщения нет")
	}

	msg := &pb.OutgoingMessage{}
	if err := proto.Unmarshal(body, msg); err != nil {
		return push.Envelope{}, fmt.Errorf("разбор сообщения конверта: %w", err)
	}
	env.Message = msg
	return env, nil
}

// decodeRef разбирает получателя фиксированной длины.
func decodeRef(packed []byte) (channel.Ref, error) {
	if len(packed) != refSize {
		return channel.Ref{}, fmt.Errorf("разбор получателя конверта: %d байт вместо %d", len(packed), refSize)
	}
	private, err := channel.IDFromBytes(packed[:len(channel.ID{})])
	if err != nil {
		return channel.Ref{}, fmt.Errorf("разбор приватной части получателя: %w", err)
	}
	public, err := channel.IDFromBytes(packed[len(channel.ID{}) : 2*len(channel.ID{})])
	if err != nil {
		return channel.Ref{}, fmt.Errorf("разбор публичной части получателя: %w", err)
	}
	return channel.Ref{Private: private, Public: public, HasPublic: packed[refSize-1] != 0}, nil
}
