package channel

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Канал — 16 сырых байт; в URL и логах он живёт как 32 hex-символа строго в
// нижнем регистре (docs/compatibility.md §3.1). ParseID и Hex обязаны быть
// взаимно обратными, а всё, что не является 32 hex-символами нижнего
// регистра, — отвергаться, не нормализуясь.
func TestParseIDRoundTrip(t *testing.T) {
	const raw = "53579c023fc34a1fe22cb57a74ef5ae7"

	id, err := ParseID(raw)
	require.NoErrorf(t, err, "валидный 32-символьный hex обязан разбираться")
	assert.Equalf(t, raw, id.Hex(), "Hex обязан вернуть исходную строку без изменений")
}

func TestParseIDRejectsMalformed(t *testing.T) {
	cases := map[string]string{
		"верхний регистр":           "53579C023FC34A1FE22CB57A74EF5AE7",
		"короче 32":                 "53579c023fc34a1fe22cb57a74ef5ae",
		"длиннее 32":                "53579c023fc34a1fe22cb57a74ef5ae7a",
		"не hex":                    "53579c023fc34a1fe22cb57a74ef5aeg",
		"пустая строка":             "",
		"16 байт, но не hex-запись": "53579c02-3fc3-4a1f-e22c-b57a74ef5ae7",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseID(raw)
			assert.Errorf(t, err, "%q не должен разбираться как идентификатор канала", raw)
		})
	}
}

// В protobuf канал приходит сырыми байтами, а не hex-записью, и единственная
// проверка формата у оригинала — «Buffer длиной ровно 16»
// (docs/compatibility.md §4.2, код 4019).
func TestIDFromBytes(t *testing.T) {
	id, err := ParseID("53579c023fc34a1fe22cb57a74ef5ae7")
	require.NoErrorf(t, err, "образец обязан разбираться")

	got, err := IDFromBytes(id.Bytes())
	require.NoErrorf(t, err, "шестнадцать байт обязаны приниматься")
	assert.Equalf(t, id, got, "разбор из байтов и из hex обязаны давать одно значение")
}

func TestIDFromBytesRejectsWrongLength(t *testing.T) {
	cases := map[string]int{"пусто": 0, "пятнадцать байт": 15, "семнадцать байт": 17}
	for name, size := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := IDFromBytes(make([]byte, size))
			assert.Errorf(t, err, "идентификатор канала длиной %d байт обязан отвергаться", size)
		})
	}
}

// Нулевой идентификатор канала — это «части нет», а не канал из тридцати двух
// нулей: получатель публикации, адресованный публичным идентификатором,
// приходит в хранилище как Ref без приватной части (Receiver.isPrivate = false
// оригинала). Настоящих каналов с нулевым идентификатором не бывает — они
// порождаются как md5.
func TestIDIsZeroTellsMissingPartFromRealChannel(t *testing.T) {
	existing, err := ParseID("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)

	assert.Falsef(t, existing.IsZero(), "настоящий канал %s не может считаться отсутствующим", existing)
	assert.Truef(t, ID{}.IsZero(), "нулевой ID — признак отсутствующей части Ref")

	zeros, err := ParseID(strings.Repeat("0", 32))
	require.NoErrorf(t, err, "тридцать два нуля — синтаксически корректный идентификатор")
	assert.Truef(t, zeros.IsZero(), "разобранные тридцать два нуля и zero value типа — одно значение")
}
