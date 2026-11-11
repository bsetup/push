// Package protocol описывает проводной контракт push-сервера: идентификатор
// сообщения, легаси-текстовый кодек, кадр protobuf и таблицу прикладных кодов
// ошибок (docs/compatibility.md §5–§7).
package protocol

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"time"
)

// Разряды идентификатора сообщения. Внешний формат неизменен: 26 десятичных
// цифр, они же 13 сырых байт при чтении как hex. Состав старших и младших цифр
// у нас отличается от оригинала (ADR-0002), формат — нет.
const (
	// midBytes — длина mid на проводе: OutgoingMessage.id, 13 сырых байт.
	midBytes = 13
	// midDigits — длина mid в URL, заголовке Last-Message-Id и легаси-формате.
	midDigits = 2 * midBytes
	// createdDigits — старшие цифры: unix-время создания в секундах.
	createdDigits = 10
	// counterDigits — младшие цифры: монотонный счётчик арендатора. В
	// легаси-формате это же число уходит полем id (FR-26).
	counterDigits = midDigits - createdDigits

	// maxCreated и maxCounter — предельные значения частей: больше не влезает
	// в отведённые десятичные разряды, а ширина частей фиксирована.
	maxCreated = 9999999999
	maxCounter = 9999999999999999
)

// MessageID — идентификатор сообщения (`mid`). Хранится в том виде, в каком
// уходит на провод: 13 сырых байт. Печатается 26 десятичными цифрами, и
// лексикографический порядок печати совпадает с хронологическим (FR-27) —
// обе части имеют фиксированную ширину с ведущими нулями.
type MessageID [midBytes]byte

// ParseMessageID разбирает внешнюю запись mid: ровно 26 десятичных цифр по
// регулярке оригинала ^[0-9]{26}$ (docs/compatibility.md §2.1). Буквы
// hex-алфавита декодировались бы, но выходят за грамматику и отвергаются.
//
// Строку чужой длины отказ не цитирует, а называет её длину: курсор приходит
// из query, и цитата строки до max_header_bytes стоила бы мегабайтов на
// отказ, который вызывающий отбрасывает (СК-201).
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

// MessageIDFromBytes принимает mid в проводном виде — 13 байт из
// OutgoingMessage.id. Полубайт со значением больше 9 дал бы букву hex и
// нарушил бы грамматику ^[0-9]{26}$ на обратном пути в URL докачки.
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

// NewMessageID собирает mid из времени создания и счётчика арендатора
// (ADR-0002). Обе части выдаёт хранилище одной атомарной операцией — партией в
// Store.Commit (ADR-0040, IssueRange); здесь только кодирование.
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

// String возвращает внешнюю запись mid — 26 десятичных цифр.
func (m MessageID) String() string { return hex.EncodeToString(m[:]) }

// Bytes возвращает копию проводного представления — 13 байт для
// OutgoingMessage.id.
func (m MessageID) Bytes() []byte {
	b := make([]byte, midBytes)
	copy(b, m[:])
	return b
}

// Created — время создания сообщения, зашитое в старшие цифры (ADR-0002).
// Именно оно делает возможной сборку мусора по диапазону mid (ADR-0008).
// Старших цифр десять, то есть значение не больше 9 999 999 999 и заведомо
// помещается в знаковый счётчик секунд.
func (m MessageID) Created() time.Time {
	var sec int64
	for i := range createdDigits {
		sec = sec*10 + int64(m.nibble(i))
	}
	return time.Unix(sec, 0).UTC()
}

// Counter — числовое значение младших 16 цифр: монотонный счётчик арендатора.
// Это же число уходит полем id легаси-формата (FR-26).
func (m MessageID) Counter() uint64 {
	var v uint64
	for i := createdDigits; i < midDigits; i++ {
		v = v*10 + uint64(m.nibble(i))
	}
	return v
}

// IsZero отличает нулевой идентификатор от содержательного: zero value типа —
// это mid из 26 нулей.
func (m MessageID) IsZero() bool { return m == MessageID{} }

// Compare сравнивает идентификаторы в том же порядке, в каком их сравнивает
// хранилище: побайтово, что при фиксированной ширине частей совпадает и с
// хронологическим порядком, и с порядком 26 цифр как строки (FR-27). На этом
// порядке держатся выборка «строго после курсора» и диапазонный запрос
// сборщика мусора (ADR-0008), поэтому сравнение живёт рядом с типом, а не
// повторяется в каждом драйвере.
func (m MessageID) Compare(other MessageID) int { return bytes.Compare(m[:], other[:]) }

// nibble отдаёт i-ю десятичную цифру mid прямо из полубайта, без промежуточной
// строки. Значение цифры не больше 9 у любого mid, прошедшего конструкторы.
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
