package channel

import (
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
