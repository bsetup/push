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

type Verifier struct {
	algo func() hash.Hash
	key  []byte

	size int

	// test: пустой ключ отключает диагностику, а не задаёт пустой ключ.
	test []byte
}

var algos = map[string]func() hash.Hash{
	"sha1":   sha1.New,
	"sha256": sha256.New,
	"sha384": sha512.New384,
	"sha512": sha512.New,
}

func NewVerifier(algo string, key []byte) (*Verifier, error) {
	newHash, ok := algos[algo]
	if !ok {
		return nil, fmt.Errorf("неизвестный алгоритм подписи %q", algo)
	}
	return &Verifier{algo: newHash, key: append([]byte(nil), key...), size: newHash().Size()}, nil
}

// WithTestKey не меняет v: реестр уже мог выдать его в снимке.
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

func (v *Verifier) validHex(data []byte, sigHex string) bool {
	want, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	if hmac.Equal(v.digest(data), want) {
		return true
	}
	return v.testValid(data, want)
}

func (v *Verifier) testValid(data, want []byte) bool {
	if len(v.test) == 0 {
		return false
	}
	mac := hmac.New(v.algo, v.test)
	mac.Write(data)
	return hmac.Equal(mac.Sum(nil), want)
}
