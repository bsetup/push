package channel

import (
	"crypto/hmac"
	"encoding/hex"
)

// VerifyPublicReceiver принимает ID любой длины: длину проверяют после подписи.
func (v *Verifier) VerifyPublicReceiver(id, sig []byte) bool {
	return hmac.Equal(v.digest([]byte("public:"+hex.EncodeToString(id))), sig)
}

func (v *Verifier) VerifyBody(body []byte, sigHex string) bool {
	return v.strictHex(body, sigHex)
}

func (v *Verifier) VerifyQuery(channelID, sigHex string) bool {
	return v.strictHex([]byte(channelID), sigHex)
}

// SignatureWellFormed позволяет отказать до чтения тела (ADR-0075).
func (v *Verifier) SignatureWellFormed(sigHex string) bool {
	if len(sigHex) != 2*v.size {
		return false
	}
	for i := range len(sigHex) {
		if c := sigHex[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (v *Verifier) strictHex(data []byte, sigHex string) bool {
	if !v.SignatureWellFormed(sigHex) {
		return false
	}
	want, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	return hmac.Equal(v.digest(data), want)
}
