package memory

import (
	"math"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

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
