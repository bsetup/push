package protocol

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Эталонный mid со стенда: docs/compatibility.md §6.2 — тот же, что уходит в
// OutgoingMessage.id, Last-Message-Id и поле mid легаси-формата. Первые 10 цифр
// (1785874935) — unix-время создания, последние 16 — счётчик арендатора
// (ADR-0002); в легаси-формате счётчик и есть поле id (FR-26).
const (
	labMID        = "17858749350000000000000003"
	labMIDCreated = 1785874935
	labMIDCounter = 3
)

// labMIDBytes — те же 26 цифр, прочитанные как hex: 13 сырых байт
// OutgoingMessage.id (docs/compatibility.md §7.1).
var labMIDBytes = []byte{0x17, 0x85, 0x87, 0x49, 0x35, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03}

// FR-26: внешний формат — ровно 26 десятичных цифр, они же 13 байт при
// hex-декодировании. Разбор и обратное кодирование обязаны быть взаимно
// обратными байт-в-байт, иначе ломается докачка по курсору.
func TestParseMessageIDDecodesTwentySixDigitsToThirteenBytes(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoErrorf(t, err, "эталонный mid со стенда обязан разбираться")

	assert.Equalf(t, labMIDBytes, id.Bytes(),
		"26 цифр читаются как hex и дают ровно 13 байт OutgoingMessage.id")
	assert.Lenf(t, id.Bytes(), 13, "идентификатор сообщения — ровно 13 байт")
	assert.Equalf(t, labMID, id.String(), "обратное кодирование обязано вернуть исходные 26 цифр")
}

// Ровно 26 десятичных цифр и ничего иного: регулярка оригинала ^[0-9]{26}$
// (docs/compatibility.md §2.1). Буквы hex-алфавита формально декодировались бы,
// но выходят за грамматику — их обязано отвергать.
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

// Курсор mid приходит из query подписки, и длину его ничто не держит, кроме
// предела заголовков (max_header_bytes: по умолчанию 64 КиБ, эксплуатант
// вправе поднять до мегабайта и выше, ADR-0061). Отказ разбора
// не цитирует строку чужой длины: цитата мегабайта управляющих символов —
// около 30 МБ выделений и миллисекунды на запрос ради ошибки, которую
// транспорт отбрасывает (СК-201). Строку верной длины — 26 байт — отказ
// по-прежнему называет.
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

// ADR-0002: mid собирается из unix-времени создания (10 цифр) и монотонного
// счётчика арендатора (16 цифр). Именно это разбиение делает возможной сборку
// мусора по времени, зашитому в идентификатор.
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

// Обе части имеют жёсткий десятичный разряд: выход за него сломал бы длину
// mid, а значит — внешний контракт. Отказ обязан быть явным, а не молчаливым
// усечением (NFR-13).
func TestNewMessageIDRejectsPartsOutOfRange(t *testing.T) {
	maxCreated := time.Unix(9999999999, 0)
	const maxCounter = uint64(9999999999999999)

	id, err := NewMessageID(maxCreated, maxCounter)
	require.NoErrorf(t, err, "предельные значения обеих частей обязаны собираться")
	assert.Equalf(t, strings.Repeat("9", 26), id.String(), "предельный mid — 26 девяток")

	// Предел каждой части ловится дважды: явной проверкой и длиной результата
	// в ParseMessageID. Чтобы тест доказывал именно явную проверку, он требует
	// сообщения, называющего вышедшую за разряд часть, — сообщение об ошибке
	// здесь и есть то, по чему эксплуатант поймёт причину (NFR-13).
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

// Нулевой mid — законное значение: 26 нулей. Он же — zero value типа, поэтому
// «пусто» и «нуль» обязаны различаться явным предикатом, а не сравнением строк.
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

// На проводе mid приходит 13 сырыми байтами (OutgoingMessage.id), и не всякие
// 13 байт являются mid: полубайт со значением больше 9 дал бы букву hex и
// нарушил бы грамматику ^[0-9]{26}$ на обратном пути в URL докачки.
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

// Проверка десятичности смотрит на оба полубайта каждого байта и пропускает
// девятку в старшем: 0x90 — это цифры «9» и «0», законный кусок mid. Аудит
// П11-04: мутанты «старший полубайт ≥ 9» и «оба полубайта сразу» выживали —
// эталонный mid не несёт ни девятки, ни буквы в одном полубайте.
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

// FR-27: лексикографический порядок 26 цифр обязан совпадать с хронологическим,
// иначе докачка «всё, что строго позже курсора» отдаёт не то. Это свойство
// держится на фиксированной ширине обеих частей с ведущими нулями.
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

// Круговой обход через все три представления: строка URL, 13 байт провода и
// разобранные части. Расхождение любого перехода ломает докачку.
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

// Bytes отдаёт копию: mid уходит в protobuf-поле и в лог, и правка вернувшегося
// среза не должна менять сам идентификатор.
func TestMessageIDBytesReturnsCopy(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	b := id.Bytes()
	b[0] = 0xff

	assert.Equalf(t, labMID, id.String(), "правка возвращённого среза не должна менять идентификатор")
}

// FR-27: докачка по курсору держится на том, что порядок mid как байтовой
// строки совпадает с хронологическим. Сравнение объявлено рядом с типом, а не
// пересобирается в каждом драйвере хранилища: диапазонные запросы GC и выборка
// «строго после курсора» опираются ровно на этот порядок (ADR-0002, ADR-0008).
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
