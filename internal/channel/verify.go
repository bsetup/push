package channel

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
)

// Verifier проверяет подписи одного арендатора: алгоритм и ключ фиксируются
// при создании. Ключ — байты строки конфига как есть, без hex-декодирования
// (FR-04): боевой ключ содержит символы вне hex-алфавита.
type Verifier struct {
	algo func() hash.Hash
	key  []byte

	// size — длина дайджеста алгоритма в байтах: подпись публикации — два
	// hex-знака на байт (SignatureWellFormed).
	size int

	// test — диагностический ключ (security.test_key). Подписи каналов он
	// проходит наравне с ключом арендатора, и подписанный им запрос
	// помечается диагностическим (Diagnostic, FR-53). Пустой означает
	// выключенный механизм, а не ключ из пустой строки.
	test []byte
}

// Допустимые значения security.algo и tenant[].algo — в главах network.md и
// tenants.md справочника docs/configuration/params/.
var algos = map[string]func() hash.Hash{
	"sha1":   sha1.New,
	"sha256": sha256.New,
	"sha384": sha512.New384,
	"sha512": sha512.New,
}

// NewVerifier создаёт проверяющего для алгоритма algo; ключ в текст ошибки
// не попадает (NFR-22).
func NewVerifier(algo string, key []byte) (*Verifier, error) {
	newHash, ok := algos[algo]
	if !ok {
		return nil, fmt.Errorf("неизвестный алгоритм подписи %q", algo)
	}
	return &Verifier{algo: newHash, key: append([]byte(nil), key...), size: newHash().Size()}, nil
}

// WithTestKey возвращает копию проверяющего с диагностическим ключом, при
// пустом ключе — сам v. v не меняется: реестр арендаторов раздаёт
// верификаторы снимком, и правка на месте меняла бы на ходу уже выданную
// проверку.
func (v *Verifier) WithTestKey(key []byte) *Verifier {
	if len(key) == 0 {
		return v
	}
	return &Verifier{algo: v.algo, key: v.key, size: v.size, test: append([]byte(nil), key...)}
}

func (v *Verifier) digest(data []byte) []byte {
	mac := hmac.New(v.algo, v.key)
	mac.Write(data)
	return mac.Sum(nil)
}

// validHex проверяет подпись, пришедшую hex-строкой (из URL). Сравнение — за
// постоянное время (NFR-19): hmac.Equal вместо сравнения строк оригинала, на
// результат это не влияет (docs/compatibility/requests.md §3.4).
func (v *Verifier) validHex(data []byte, sigHex string) bool {
	want, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	if hmac.Equal(v.digest(data), want) {
		return true
	}
	// Диагностический ключ проверяется вторым и только если задан. Время
	// выдаёт лишь исход проверки: сошёлся боевой ключ — HMAC один, иначе два.
	// Байты подписи оно не выдаёт: обе ветки сравнивают через hmac.Equal
	// (NFR-19).
	return v.testValid(data, want)
}

// testValid проверяет подпись диагностическим ключом (FR-53).
func (v *Verifier) testValid(data, want []byte) bool {
	if len(v.test) == 0 {
		return false
	}
	mac := hmac.New(v.algo, v.test)
	mac.Write(data)
	return hmac.Equal(mac.Sum(nil), want)
}
