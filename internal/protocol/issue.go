package protocol

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

// Выдача mid партией (ADR-0002, ADR-0040). Секунду и счётчик выдаёт хранилище
// одной атомарной операцией; здесь — то, что у всех хранилищ общее: проверка
// выданного, сборка mid подряд и проводное представление сообщения с ним.

// ErrCounterExhausted — счётчик арендатора вышел за шестнадцать цифр
// (ADR-0020). Партия не фиксируется, и следующая попытка упрётся в тот же
// предел, а не получит испорченный mid.
var ErrCounterExhausted = errors.New("счётчик арендатора исчерпан")

// ErrCounterCorrupted — хранилище выдало значение счётчика, которого при
// приращении на размер партии быть не может.
var ErrCounterCorrupted = errors.New("счётчик арендатора испорчен")

// IssueRange — mid партии из n сообщений: секунда sec и счётчики
// first…first+n−1 подряд, в порядке партии. Отказ называет вышедшее за
// разряд значение — без него причину не отличить от отказа хранилища.
func IssueRange(sec, first int64, n int) ([]MessageID, error) {
	if n < 1 {
		return nil, fmt.Errorf("партия из %d сообщений", n)
	}
	if first < 1 {
		return nil, fmt.Errorf("%w: первое значение партии %d", ErrCounterCorrupted, first)
	}
	if last := first + int64(n) - 1; last > maxCounter {
		return nil, fmt.Errorf("%w: последнее значение партии %d не представимо %d десятичными цифрами",
			ErrCounterExhausted, last, counterDigits)
	}
	ids := make([]MessageID, n)
	for i := range ids {
		id, err := NewMessageID(time.Unix(sec, 0), uint64(first)+uint64(i)) //nolint:gosec // first проверен: положителен
		if err != nil {
			return nil, err
		}
		ids[i] = id
	}
	return ids, nil
}

// EncodeIssued — сообщение с выданным mid в проводном виде: id — сам mid,
// created — его секунды (других часов у сообщения нет, ADR-0002), expiry —
// срок, уже ограниченный хранилищем (FR-29); тело и отправитель — как есть.
// Так сообщение лежит в истории и так уходит докачкой; исходное сообщение не
// меняется — оно принадлежит вызывающему.
func EncodeIssued(id MessageID, msg *pb.OutgoingMessage, expiry uint32) ([]byte, error) {
	body, err := proto.Marshal(&pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    msg.GetBody(),
		Expiry:  expiry,
		Created: uint32(id.Created().Unix()), //nolint:gosec // секунды mid — десять цифр, uint32 их вмещает до 2106 года
		Sender:  msg.GetSender(),
	})
	if err != nil {
		return nil, fmt.Errorf("кодирование сообщения %s: %w", id, err)
	}
	return body, nil
}
