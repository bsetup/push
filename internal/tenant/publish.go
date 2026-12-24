package tenant

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"

	"bsetup-push/internal/config"
)

var ErrPublishUnauthorized = errors.New("публикация не доказала права публиковать в арендатора")

// RefusalReason — закрытый набор значений метки без логинов
// и паролей (ADR-0075, п. 12).
type RefusalReason string

const (
	ReasonNoPassword RefusalReason = "no_password"

	ReasonWrongPassword RefusalReason = "wrong_password"

	ReasonNoSignature RefusalReason = "no_signature"

	ReasonMalformedSignature RefusalReason = "malformed_signature"

	ReasonWrongSignature RefusalReason = "wrong_signature"
)

//nolint:errname // имя закреплено ADR-0075, п. 12: это отказ клиенту с кодом 4026 и причиной, а не сбой процесса
type PublishRefusal struct {
	Reason RefusalReason
}

func (e PublishRefusal) Error() string {
	return ErrPublishUnauthorized.Error() + ": " + e.Reason.text()
}

func (e PublishRefusal) Unwrap() error { return ErrPublishUnauthorized }

func (r RefusalReason) text() string {
	switch r {
	case ReasonNoPassword:
		return "пароль Basic не предъявлен"
	case ReasonWrongPassword:
		return "пароль Basic не равен секрету публикации"
	case ReasonNoSignature:
		return "подпись signature не предъявлена"
	case ReasonMalformedSignature:
		return "подпись signature не в записи строчными hex-цифрами длины дайджеста"
	case ReasonWrongSignature:
		return "подпись signature не сошлась с ключом арендатора"
	}
	return string(r)
}

// Credentials: пустой User означает отсутствие логина; способ проверки
// выбирается по арендатору (ADR-0075, ADR-0076).
type Credentials struct {
	User     string
	Password Secret

	// Signature — первое значение query-параметра signature.
	Signature string

	// SignsChannelID выбирает подпись ChannelID: раскодированного
	// значения CHANNEL_ID до разбора, пустого при отсутствии параметра.
	SignsChannelID bool
	ChannelID      string
}

// AuthorizePublisher выбирает защиту по арендатору, не по входу;
// логин уже проверен Resolve (ADR-0075, п. 6–7).
func AuthorizePublisher(t *Tenant, c Credentials) error {
	if t.publisher != nil {
		return checkSignature(t, c)
	}
	switch t.PublishAuth {
	case config.PublishAuthNetwork:
		return nil
	case config.PublishAuthBasic:
		return checkPassword(t, c)
	}
	return fmt.Errorf("арендатор %q: способ защиты публикации %q проверке не известен", t.ID, t.PublishAuth)
}

// VerifyPublication проверяет сырое тело, включая пустое,
// до разбора и ACK (ADR-0076, п. 6).
func VerifyPublication(t *Tenant, signature string, body []byte) error {
	if t.publisher == nil {
		return nil
	}
	if !t.publisher.VerifyBody(body, signature) {
		return PublishRefusal{Reason: ReasonWrongSignature}
	}
	return nil
}

func checkSignature(t *Tenant, c Credentials) error {
	switch {
	case c.Signature == "":
		return PublishRefusal{Reason: ReasonNoSignature}
	case !t.publisher.SignatureWellFormed(c.Signature):
		return PublishRefusal{Reason: ReasonMalformedSignature}
	case c.SignsChannelID && !t.publisher.VerifyQuery(c.ChannelID, c.Signature):
		return PublishRefusal{Reason: ReasonWrongSignature}
	}
	return nil
}

func checkPassword(t *Tenant, c Credentials) error {
	if c.User == "" || c.Password.Empty() {
		return PublishRefusal{Reason: ReasonNoPassword}
	}
	if !sameSecret(c.Password, t.PublishSecret) {
		return PublishRefusal{Reason: ReasonWrongPassword}
	}
	return nil
}

// sameSecret сравнивает хеши постоянной длины, чтобы время сравнения
// не раскрывало длину секрета (ADR-0075, п. 10).
func sameSecret(presented, secret Secret) bool {
	got, want := sha256.Sum256(presented.Bytes()), sha256.Sum256(secret.Bytes())
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
