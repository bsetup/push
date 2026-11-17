package channel

import (
	"crypto/hmac"
	"encoding/hex"
)

// Схемы №3–№5 из пяти подписываемых значений (docs/compatibility.md §3.3).
// Схемы №1 и №2 живут внутри ParseChannelID: их нельзя вынести наружу, не
// открыв способ пропустить обязательную проверку пары private:public (FR-06).

// VerifyPublicReceiver — схема №3: публичный получатель в protobuf.
// Подписывается ASCII-строка "public:"+hex(id); подпись приходит сырыми
// байтами (Receiver.signature), сравнение — hmac.Equal (NFR-19).
// Идентификатор — байты поля как есть, любой длины: у недоверенного подпись
// проверяется раньше длины, как у оригинала (application.js:441-470).
func (v *Verifier) VerifyPublicReceiver(id, sig []byte) bool {
	return hmac.Equal(v.digest([]byte("public:"+hex.EncodeToString(id))), sig)
}

// Схемы №4 и №5 подписывают публикацию облачного режима (ADR-0076, п. 6) и
// проверяются строже подписей каналов: подпись записана так, как её пишет
// hash_hmac модуля pull, — строчными hex-цифрами ровно длины дайджеста
// алгоритма арендатора, — и сверяется только с ключом арендатора.
// Диагностический ключ (FR-53), который проходит подписи каналов, подпись
// публикации не проходит: он открывал бы публикацию в любого облачного
// арендатора. Оригинал принимает здесь только ^[a-f0-9]{40}$, то есть sha1
// (connection.js:59-64); у нас длину задаёт алгоритм арендатора
// (docs/compatibility.md §3.2).

// VerifyBody — схема №4: сырые байты тела запроса как есть, пустое тело тоже;
// подпись — значение query-параметра signature.
func (v *Verifier) VerifyBody(body []byte, sigHex string) bool {
	return v.strictHex(body, sigHex)
}

// VerifyQuery — схема №5: раскодированное значение query-параметра CHANNEL_ID
// целиком, как строка, до разбора на элементы; отсутствующий параметр —
// пустая строка.
func (v *Verifier) VerifyQuery(channelID, sigHex string) bool {
	return v.strictHex([]byte(channelID), sigHex)
}

// SignatureWellFormed отвечает, записана ли подпись публикации так, как её
// пишет hash_hmac: строчные hex-цифры, два знака на байт дайджеста. Формат
// проверяется отдельно от самой подписи: неверный формат — отказ до чтения
// тела (ADR-0075, п. 9).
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

// strictHex сверяет подпись публикации с HMAC ключа арендатора за постоянное
// время (NFR-19). Диагностический ключ не проверяется вовсе.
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
