// Package channel разбирает параметр CHANNEL_ID по грамматике оригинала и
// проверяет пять схем HMAC-подписи (docs/compatibility.md §3, FR-01–FR-07).
package channel

import (
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrWrongChannelID — список каналов пуст, не разобрался по грамматике или
// хотя бы одна обязательная подпись не сошлась. Частичного успеха нет: ошибка
// любого элемента отбрасывает весь список (FR-03). Протокольный код — 4010
// («Wrong Channel Id.»); отображение живёт одной таблицей в internal/protocol
// (protocol.CodeOf), этот пакет о ней не знает.
var ErrWrongChannelID = errors.New("неверный CHANNEL_ID")

// ID — канал: 16 сырых байт. В URL и логах живёт как 32 hex-символа строго в
// нижнем регистре.
type ID [16]byte

// ParseID разбирает 32-символьную hex-запись канала. Верхний регистр
// отвергается, а не нормализуется (FR-02): PHP-сторона всегда шлёт нижний,
// а hex.Decode сам по себе принял бы и верхний.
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

// IDFromBytes принимает канал в том виде, в каком он приходит в protobuf, —
// сырыми байтами. Единственная проверка формата у оригинала здесь та же, что и
// у нас: длина ровно 16 байт, никаких требований к содержимому
// (docs/compatibility.md §4.2; несовпадение — код 4019).
func IDFromBytes(b []byte) (ID, error) {
	var id ID
	if len(b) != len(id) {
		return ID{}, fmt.Errorf("идентификатор канала — это %d байт, а не %d", len(id), len(b))
	}
	copy(id[:], b)
	return id, nil
}

// Hex возвращает каноническую 32-символьную запись канала.
func (id ID) Hex() string { return hex.EncodeToString(id[:]) }

// Bytes — канал на проводе: копия, потому что protobuf-сообщение живёт дольше
// вызова и не должно получить ссылку на чужой массив.
func (id ID) Bytes() []byte { return append([]byte(nil), id[:]...) }

func (id ID) String() string { return id.Hex() }

// IsZero сообщает, что части нет. Идентификаторы каналов порождаются как md5,
// поэтому нулевое значение не может принадлежать настоящему каналу — и служит
// признаком отсутствующей части Ref.
func (id ID) IsZero() bool { return id == ID{} }

// Ref — разобранный элемент CHANNEL_ID: приватный канал и необязательный
// публичный псевдоним. Публичный канал не существует сам по себе — он лишь
// отображается в приватный в реестре соединений.
//
// Тот же тип адресует получателя публикации, у которого частей ровно одна
// (Receiver.isPrivate оригинала): приватный получатель — Ref с одним Private,
// публичный — Ref с Public и HasPublic при нулевом Private. Хранилище ведёт
// два независимых пространства индекса, приватное и публичное, и потому
// адресует ровно то, что несёт Ref (docs/architecture.md §3).
type Ref struct {
	Private   ID
	Public    ID
	HasPublic bool
}
