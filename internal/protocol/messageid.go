package protocol

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"time"
)

const (
	midBytes = 13

	midDigits = 2 * midBytes

	createdDigits = 10

	counterDigits = midDigits - createdDigits

	maxCreated = 9999999999
	maxCounter = 9999999999999999
)

type MessageID [midBytes]byte

// Ошибка длины не цитирует курсор: его размер ограничен только заголовком запроса.
func ParseMessageID(s string) (MessageID, error) {
	if len(s) != midDigits {
		return MessageID{}, fmt.Errorf(
			"идентификатор сообщения — это %d десятичных цифр, получено %d байт",
			midDigits,
			len(s),
		)
	}
	if !isDecimal(s) {
		return MessageID{}, fmt.Errorf("идентификатор сообщения — это %d десятичных цифр, получено %q", midDigits, s)
	}
	var id MessageID
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return MessageID{}, fmt.Errorf("идентификатор сообщения %q не читается как hex: %w", s, err)
	}
	return id, nil
}

func MessageIDFromBytes(b []byte) (MessageID, error) {
	if len(b) != midBytes {
		return MessageID{}, fmt.Errorf("идентификатор сообщения — это %d байт, получено %d", midBytes, len(b))
	}
	for i, c := range b {
		if c>>4 > 9 || c&0x0f > 9 {
			return MessageID{}, fmt.Errorf("байт %d идентификатора сообщения (%#02x) не является парой десятичных цифр", i, c)
		}
	}
	var id MessageID
	copy(id[:], b)
	return id, nil
}

func NewMessageID(created time.Time, counter uint64) (MessageID, error) {
	sec := created.Unix()
	if sec < 0 || sec > maxCreated {
		return MessageID{}, fmt.Errorf("время создания %s не представимо %d десятичными цифрами",
			created.UTC().Format(time.RFC3339), createdDigits)
	}
	if counter > maxCounter {
		return MessageID{}, fmt.Errorf("счётчик %d не представим %d десятичными цифрами", counter, counterDigits)
	}
	return ParseMessageID(fmt.Sprintf("%0*d%0*d", createdDigits, sec, counterDigits, counter))
}

func (m MessageID) String() string { return hex.EncodeToString(m[:]) }

func (m MessageID) Bytes() []byte {
	b := make([]byte, midBytes)
	copy(b, m[:])
	return b
}

func (m MessageID) Created() time.Time {
	var sec int64
	for i := range createdDigits {
		sec = sec*10 + int64(m.nibble(i))
	}
	return time.Unix(sec, 0).UTC()
}

func (m MessageID) Counter() uint64 {
	var v uint64
	for i := createdDigits; i < midDigits; i++ {
		v = v*10 + uint64(m.nibble(i))
	}
	return v
}

func (m MessageID) IsZero() bool { return m == MessageID{} }

func (m MessageID) Compare(other MessageID) int { return bytes.Compare(m[:], other[:]) }

func (m MessageID) nibble(i int) byte {
	if i%2 == 0 {
		return m[i/2] >> 4
	}
	return m[i/2] & 0x0f
}

func isDecimal(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
