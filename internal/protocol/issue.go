package protocol

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

var ErrCounterExhausted = errors.New("счётчик арендатора исчерпан")

var ErrCounterCorrupted = errors.New("счётчик арендатора испорчен")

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
		id, err := NewMessageID(time.Unix(sec, 0), uint64(first)+uint64(i))
		if err != nil {
			return nil, err
		}
		ids[i] = id
	}
	return ids, nil
}

// EncodeIssued не изменяет сообщение вызывающего.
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
