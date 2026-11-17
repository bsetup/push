package tenant

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"

	"bsetup-push/internal/config"
)

// ErrPublishUnauthorized — публикация не доказала права публиковать в
// найденного арендатора. Протокольный код — 4026 («Wrong request
// signature.», ADR-0075). Причину отказа несёт PublishRefusal, который этот
// сентинел оборачивает.
var ErrPublishUnauthorized = errors.New("публикация не доказала права публиковать в арендатора")

// RefusalReason — причина отказа 4026: значение метки reason счётчика отказов
// защиты публикации и часть ключа прореживания записи (ADR-0075, п. 12). Набор
// закрыт — метка не растёт с запросами, — и ни логина, ни пароля в нём нет.
type RefusalReason string

const (
	// ReasonNoPassword — basic-арендатору пароль не предъявлен: нет заголовка
	// Basic, логин в нём пуст или пуст пароль.
	ReasonNoPassword RefusalReason = "no_password"

	// ReasonWrongPassword — предъявленный пароль не равен секрету публикации
	// арендатора.
	ReasonWrongPassword RefusalReason = "wrong_password"

	// ReasonNoSignature — облачному арендатору подпись не предъявлена:
	// параметра signature нет или он пуст (ADR-0076, п. 6).
	ReasonNoSignature RefusalReason = "no_signature"

	// ReasonMalformedSignature — подпись не в записи hash_hmac: не строчные
	// hex-цифры или не длина дайджеста алгоритма арендатора.
	ReasonMalformedSignature RefusalReason = "malformed_signature"

	// ReasonWrongSignature — подпись не равна HMAC ключа арендатора над телом
	// (схема №4) или над CHANNEL_ID (схема №5).
	ReasonWrongSignature RefusalReason = "wrong_signature"
)

// PublishRefusal — отказ 4026 с причиной. Оборачивает ErrPublishUnauthorized:
// код отказа находит errors.Is по сентинелу, причину — один errors.As.
//
//nolint:errname // имя закреплено ADR-0075, п. 12: это отказ клиенту с кодом 4026 и причиной, а не сбой сервера
type PublishRefusal struct {
	Reason RefusalReason
}

func (e PublishRefusal) Error() string {
	return ErrPublishUnauthorized.Error() + ": " + e.Reason.text()
}

func (e PublishRefusal) Unwrap() error { return ErrPublishUnauthorized }

// text — причина словами для записи об отказе; причина без своего текста
// называется значением метки.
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

// Credentials — что публикация предъявила в доказательство права публиковать:
// логин и пароль заголовка Basic доверенного маршрута (ADR-0075, п. 5) и
// подпись облачного режима (ADR-0076, п. 6). Нет заголовка, он не схемы Basic
// или логин пуст — «логина нет», пустое User. Пароль — Secret: правильный
// пароль и есть секрет публикации, и в записи он не попадёт ни при каком
// выводе структуры (NFR-22). Что из предъявленного проверять, решает способ
// найденного арендатора: обычному подпись не значит ничего, облачному — Basic.
type Credentials struct {
	User     string
	Password Secret

	// Signature — значение query-параметра signature, первое из повторов, как
	// у URLSearchParams.get. Пусто — подписи нет.
	Signature string

	// SignsChannelID — подписано не тело, а CHANNEL_ID: так подписывается
	// GET /pub/ (схема №5), и подпись сверяется до ограничителя частоты
	// целиком. ChannelID — подписанное значение: CHANNEL_ID раскодированный,
	// до разбора на каналы; отсутствующий параметр — пустая строка. Подпись
	// тела POST (схема №4) сверяет VerifyPublication, когда тело прочитано.
	SignsChannelID bool
	ChannelID      string
}

// AuthorizePublisher проверяет право публикации в арендатора t, которого
// нашёл Resolve, до ограничителя частоты и до чтения тела. Проверку выбирает
// способ защиты самого t, а не то, что предъявлено (ADR-0075, п. 7): портал,
// назвавший без логина clientId или Host basic-арендатора, получает отказ.
// network учётных данных не требует; basic требует пароль, равный секрету
// публикации; облачный арендатор — подпись в записи hash_hmac, а у GET — и
// верную подпись CHANNEL_ID (ADR-0076, п. 6). Иначе — PublishRefusal (4026).
// Логин здесь не сверяется: при basic-арендаторе в союзе он селектор, и
// Resolve уже нашёл по нему t или отказал 4036 (ADR-0075, п. 6).
//
// Облачный арендатор проверяется подписью раньше выбора по способу — защита
// в глубину: способа у него не бывает, но и попавший по ошибке модели не
// пропустит публикацию без подписи. Способ, которого функция не знает, —
// отказ без кода протокола, а не пропуск: реестр проставляет способ каждому
// арендатору обычного режима и проверяющего подписи публикации — каждому
// облачному, и незнакомый значит, что проверка разошлась с моделью.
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

// VerifyPublication сверяет подпись тела публикации облачного арендатора t —
// схему №4 над сырыми байтами тела, пустого тоже, — после чтения тела и до
// разбора и подтверждения приёма (ADR-0076, п. 6). signature — то же
// значение, что видела AuthorizePublisher. Арендатор обычного режима тела не
// подписывает: его публикацию защитил способ до тела, и проверять нечего.
func VerifyPublication(t *Tenant, signature string, body []byte) error {
	if t.publisher == nil {
		return nil
	}
	if !t.publisher.VerifyBody(body, signature) {
		return PublishRefusal{Reason: ReasonWrongSignature}
	}
	return nil
}

// checkSignature — проверка облачного арендатора до тела: подпись есть и
// записана так, как её пишет PHP; у GET подписан CHANNEL_ID, и подпись
// сверяется сразу целиком. Сравнение — hmac.Equal внутри channel (NFR-19),
// диагностический ключ подписи публикации не проходит.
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

// checkPassword — проверка basic-арендатора. Пустой пароль отвергается раньше
// сравнения, и пустой секрет — его реестр и так не пропускает (правила
// режима) — не совпадает ни с одним предъявленным.
func checkPassword(t *Tenant, c Credentials) error {
	if c.User == "" || c.Password.Empty() {
		return PublishRefusal{Reason: ReasonNoPassword}
	}
	if !sameSecret(c.Password, t.PublishSecret) {
		return PublishRefusal{Reason: ReasonWrongPassword}
	}
	return nil
}

// sameSecret сравнивает секреты за постоянное время (NFR-19) по SHA-256 обоих
// значений: subtle.ConstantTimeCompare на значениях разной длины отвечает
// сразу, а длина секрета переменная, и сравнение самих значений выдавало бы её
// временем ответа (ADR-0075, п. 10). У подписей длину задаёт алгоритм, и там
// хеш не нужен (ADR-0050).
func sameSecret(presented, secret Secret) bool {
	got, want := sha256.Sum256(presented.Bytes()), sha256.Sum256(secret.Bytes())
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
