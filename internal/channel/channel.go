package channel

import (
	"encoding/hex"
	"errors"
	"fmt"
)

var ErrWrongChannelID = errors.New("неверный CHANNEL_ID")

type ID [16]byte

func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != hex.EncodedLen(len(id)) || !isLowerHex(s) {
		return ID{}, errors.New("идентификатор канала — это 32 hex-символа в нижнем регистре")
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return ID{}, err
	}
	return id, nil
}

func isLowerHex(s string) bool {
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func IDFromBytes(b []byte) (ID, error) {
	var id ID
	if len(b) != len(id) {
		return ID{}, fmt.Errorf("идентификатор канала — это %d байт, а не %d", len(id), len(b))
	}
	copy(id[:], b)
	return id, nil
}

func (id ID) Hex() string { return hex.EncodeToString(id[:]) }

// Bytes возвращает новый срез, которым владеет вызывающий.
func (id ID) Bytes() []byte { return append([]byte(nil), id[:]...) }

func (id ID) String() string { return id.Hex() }

// IsZero обозначает отсутствующую часть Ref.
func (id ID) IsZero() bool { return id == ID{} }

// Ref публичного получателя содержит Public и HasPublic при нулевом Private.
type Ref struct {
	Private   ID
	Public    ID
	HasPublic bool
}
