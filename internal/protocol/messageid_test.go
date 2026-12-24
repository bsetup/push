package protocol

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Эталонный mid со стенда: site/content/docs/compatibility/formats.md §6.2.
const (
	labMID        = "17858749350000000000000003"
	labMIDCreated = 1785874935
	labMIDCounter = 3
)

var labMIDBytes = []byte{0x17, 0x85, 0x87, 0x49, 0x35, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03}

func TestParseMessageIDDecodesTwentySixDigitsToThirteenBytes(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoErrorf(t, err, "эталонный mid со стенда обязан разбираться")

	assert.Equalf(t, labMIDBytes, id.Bytes(),
		"26 цифр читаются как hex и дают ровно 13 байт OutgoingMessage.id")
	assert.Lenf(t, id.Bytes(), 13, "идентификатор сообщения — ровно 13 байт")
	assert.Equalf(t, labMID, id.String(), "обратное кодирование обязано вернуть исходные 26 цифр")
}

func TestParseMessageIDRejectsAnythingButTwentySixDigits(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "пустая строка", raw: ""},
		{name: "25 цифр — на одну меньше", raw: strings.Repeat("1", 25)},
		{name: "27 цифр — на одну больше", raw: strings.Repeat("1", 27)},
		{name: "буква hex-алфавита в нижнем регистре", raw: "1785874935000000000000000a"},
		{name: "буква hex-алфавита в верхнем регистре", raw: "1785874935000000000000000A"},
		{name: "пробел вместо цифры", raw: "1785874935 000000000000003"},
		{name: "знак минуса", raw: "-785874935 000000000000003"},
		{name: "не-ASCII цифра", raw: "178587493500000000000000٣"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseMessageID(tt.raw)
			assert.Errorf(t, err, "%q не является идентификатором сообщения и обязан быть отвергнут", tt.raw)
		})
	}
}

func TestParseMessageIDRefusalStaysShortForLongInput(t *testing.T) {
	raw := strings.Repeat("\x01", 1<<20)

	_, err := ParseMessageID(raw)

	require.Errorf(t, err, "мегабайт управляющих символов не является идентификатором сообщения")
	assert.Lessf(t, len(err.Error()), 256,
		"отказ не цитирует ввод чужой длины: в тексте отказа %d байт на вход в %d", len(err.Error()), len(raw))

	_, err = ParseMessageID("1785874935000000000000000a")
	require.Errorf(t, err, "буква hex-алфавита выходит за грамматику")
	assert.Containsf(t, err.Error(), `"1785874935000000000000000a"`, "строку верной длины отказ называет: %v", err)
}

func TestNewMessageIDComposesCreatedAndCounter(t *testing.T) {
	id, err := NewMessageID(time.Unix(labMIDCreated, 0), labMIDCounter)
	require.NoErrorf(t, err, "сборка mid из времени и счётчика обязана удаваться")

	assert.Equalf(t, labMID, id.String(),
		"собранный mid обязан совпасть с эталоном стенда байт-в-байт")
	assert.Equalf(t, int64(labMIDCreated), id.Created().Unix(),
		"первые 10 цифр обязаны читаться обратно как время создания")
	assert.Equalf(t, uint64(labMIDCounter), id.Counter(),
		"последние 16 цифр обязаны читаться обратно как счётчик")
}

func TestNewMessageIDRejectsPartsOutOfRange(t *testing.T) {
	maxCreated := time.Unix(9999999999, 0)
	const maxCounter = uint64(9999999999999999)

	id, err := NewMessageID(maxCreated, maxCounter)
	require.NoErrorf(t, err, "предельные значения обеих частей обязаны собираться")
	assert.Equalf(t, strings.Repeat("9", 26), id.String(), "предельный mid — 26 девяток")

	// Текст ошибки отличает явную проверку от отказа ParseMessageID по длине.
	_, err = NewMessageID(maxCreated.Add(time.Second), 0)
	require.Errorf(t, err, "время, не влезающее в 10 цифр, обязано быть отвергнуто")
	assert.Containsf(t, err.Error(), "время создания", "отказ обязан называть вышедшую за разряд часть: %v", err)

	_, err = NewMessageID(time.Unix(-1, 0), 0)
	require.Errorf(t, err, "отрицательное время не имеет 10-значного представления")
	assert.Containsf(t, err.Error(), "время создания", "отказ обязан называть вышедшую за разряд часть: %v", err)

	_, err = NewMessageID(time.Unix(labMIDCreated, 0), maxCounter+1)
	require.Errorf(t, err, "счётчик, не влезающий в 16 цифр, обязан быть отвергнут")
	assert.Containsf(t, err.Error(), "счётчик", "отказ обязан называть вышедшую за разряд часть: %v", err)
}

func TestZeroMessageID(t *testing.T) {
	id, err := ParseMessageID(strings.Repeat("0", 26))
	require.NoErrorf(t, err, "26 нулей — корректный идентификатор")

	assert.Equalf(t, strings.Repeat("0", 26), id.String(), "нулевой mid печатается 26 нулями")
	assert.Equalf(t, uint64(0), id.Counter(), "счётчик нулевого mid — ноль")
	assert.Truef(t, id.IsZero(), "нулевой mid обязан опознаваться предикатом")
	assert.Truef(t, MessageID{}.IsZero(), "zero value типа — тот же нулевой mid")
	assert.Equalf(t, MessageID{}, id, "разобранные 26 нулей и zero value типа — одно значение")

	labID, err := ParseMessageID(labMID)
	require.NoError(t, err)
	assert.Falsef(t, labID.IsZero(), "эталонный mid не нулевой")
}

func TestMessageIDFromBytes(t *testing.T) {
	id, err := MessageIDFromBytes(labMIDBytes)
	require.NoErrorf(t, err, "13 байт эталона обязаны приниматься")
	assert.Equalf(t, labMID, id.String(), "13 байт обязаны печататься теми же 26 цифрами")

	_, err = MessageIDFromBytes(labMIDBytes[:12])
	require.Errorf(t, err, "12 байт — не идентификатор сообщения")

	_, err = MessageIDFromBytes(append(append([]byte{}, labMIDBytes...), 0x00))
	require.Errorf(t, err, "14 байт — не идентификатор сообщения")

	notDecimal := append([]byte{}, labMIDBytes...)
	notDecimal[0] = 0xab
	_, err = MessageIDFromBytes(notDecimal)
	assert.Errorf(t, err, "полубайт больше 9 даёт букву hex и выходит за грамматику mid")
}

func TestMessageIDFromBytesChecksBothNibbles(t *testing.T) {
	valid := []byte{0x17, 0x85, 0x87, 0x49, 0x35, 0, 0, 0, 0, 0, 0, 0x90, 0x99}
	_, err := MessageIDFromBytes(valid)
	require.NoErrorf(t, err, "цифра 9 в старшем полубайте допустима")

	for _, bad := range []byte{0x1a, 0xa1, 0xaa} {
		b := append([]byte(nil), valid...)
		b[12] = bad
		_, err := MessageIDFromBytes(b)
		assert.Errorf(t, err, "байт %#02x — не пара десятичных цифр", bad)
	}
}

func TestMessageIDOrderIsChronological(t *testing.T) {
	earlier, err := NewMessageID(time.Unix(labMIDCreated, 0), 9)
	require.NoError(t, err)
	later, err := NewMessageID(time.Unix(labMIDCreated, 0), 10)
	require.NoError(t, err)
	nextSecond, err := NewMessageID(time.Unix(labMIDCreated+1, 0), 0)
	require.NoError(t, err)

	assert.Lessf(t, earlier.String(), later.String(),
		"счётчик 9 обязан быть лексикографически меньше счётчика 10 — на этом держится докачка")
	assert.Lessf(t, later.String(), nextSecond.String(),
		"следующая секунда обязана быть лексикографически больше любого счётчика предыдущей")
	assert.Lessf(t, string(earlier.Bytes()), string(later.Bytes()),
		"порядок сырых байт обязан совпадать с порядком строк")
}

func TestMessageIDRoundTrip(t *testing.T) {
	parsed, err := ParseMessageID(labMID)
	require.NoError(t, err)

	fromWire, err := MessageIDFromBytes(parsed.Bytes())
	require.NoErrorf(t, err, "байты, полученные из разобранного mid, обязаны приниматься обратно")

	assert.Equalf(t, parsed, fromWire, "переход строка→байты→строка обязан быть тождественным")
	assert.Equalf(t, hex.EncodeToString(labMIDBytes), fromWire.String(),
		"печать mid — это hex его 13 байт")

	rebuilt, err := NewMessageID(fromWire.Created(), fromWire.Counter())
	require.NoError(t, err)
	assert.Equalf(t, parsed, rebuilt, "разбор на части и обратная сборка обязаны быть тождественны")
}

func TestMessageIDBytesReturnsCopy(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	b := id.Bytes()
	b[0] = 0xff

	assert.Equalf(t, labMID, id.String(), "правка возвращённого среза не должна менять идентификатор")
}

func TestCompareOrdersMessageIDsChronologically(t *testing.T) {
	older, err := NewMessageID(time.Unix(labMIDCreated, 0), labMIDCounter)
	require.NoError(t, err)
	sameSecond, err := NewMessageID(time.Unix(labMIDCreated, 0), labMIDCounter+1)
	require.NoError(t, err)
	nextSecond, err := NewMessageID(time.Unix(labMIDCreated+1, 0), 0)
	require.NoError(t, err)

	assert.Negativef(t, older.Compare(sameSecond),
		"в пределах одной секунды порядок задаёт счётчик: %s < %s", older, sameSecond)
	assert.Negativef(t, sameSecond.Compare(nextSecond),
		"следующая секунда старше любого счётчика предыдущей: %s < %s", sameSecond, nextSecond)
	assert.Positivef(t, nextSecond.Compare(older), "сравнение антисимметрично")
	sameAsOlder := older
	assert.Zerof(t, older.Compare(sameAsOlder), "идентификатор равен самому себе")
	assert.Negativef(t, (MessageID{}).Compare(older), "нулевой mid меньше любого выданного")
}
