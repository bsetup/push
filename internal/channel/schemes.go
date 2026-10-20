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

// VerifyBody — схема №4: тело запроса как есть, подпись — hex-строка из
// query. Потребителя нет (cloudMode не реализован, docs/compatibility.md
// §3.3), но реализованы обязаны быть все пять схем (FR-05). Регулярку
// ^[a-f0-9]{40}$ оригинала здесь не воспроизводим: она жила у потребителя, а
// не в проверке подписи, — несогласованность документирована в §3.2.
func (v *Verifier) VerifyBody(body []byte, sigHex string) bool {
	return v.validHex(body, sigHex)
}

// VerifyQuery — схема №5: значение query-параметра CHANNEL_ID целиком, как
// строка, до разбора на элементы. Потребителя нет, как и у схемы №4.
func (v *Verifier) VerifyQuery(channelID, sigHex string) bool {
	return v.validHex([]byte(channelID), sigHex)
}
