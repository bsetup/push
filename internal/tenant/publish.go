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
	}
	return string(r)
}

// Credentials — что публикация предъявила в доказательство права публиковать:
// логин и пароль заголовка Basic доверенного маршрута (ADR-0075, п. 5). Нет
// заголовка, он не схемы Basic или логин пуст — «логина нет», пустое User.
// Пароль — Secret: правильный пароль и есть секрет публикации, и в записи он
// не попадёт ни при каком выводе структуры (NFR-22).
type Credentials struct {
	User     string
	Password Secret
}

// AuthorizePublisher проверяет право публикации в арендатора t, которого
// нашёл Resolve. Проверку выбирает способ защиты самого t, а не то, что
// предъявлено (ADR-0075, п. 7): портал, назвавший без логина clientId или Host
// basic-арендатора, получает отказ. network учётных данных не требует; basic
// требует пароль, равный секрету публикации, — иначе PublishRefusal (4026).
// Логин здесь не сверяется: при basic-арендаторе в союзе он селектор, и
// Resolve уже нашёл по нему t или отказал 4036 (ADR-0075, п. 6).
//
// Способ, которого функция не знает, — отказ без кода протокола, а не
// пропуск: реестр проставляет способ каждому арендатору обычного режима, и
// незнакомый значит, что проверка разошлась с моделью.
func AuthorizePublisher(t *Tenant, c Credentials) error {
	switch t.PublishAuth {
	case config.PublishAuthNetwork:
		return nil
	case config.PublishAuthBasic:
		return checkPassword(t, c)
	}
	return fmt.Errorf("арендатор %q: способ защиты публикации %q проверке не известен", t.ID, t.PublishAuth)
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
