// Package tenant — модель арендатора и определение арендатора запроса
// (ADR-0012, FR-41): один процесс обслуживает несколько порталов. Порядок
// признаков описан у Registry.Resolve. Ключ проверки подписи скрыт за
// интерфейсом KeyResolver (NFR-11), право публиковать проверяет
// AuthorizePublisher (ADR-0075).
package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

// ErrUnknownTenant — арендатор запроса не найден или отключён: префикс пути,
// логин Basic или clientId не называют включённого арендатора, признаки
// называют разных, отключён арендатор Host или единственный арендатор.
// Неизвестный Host даёт ErrTenantRequired. Протокольный код — 4036
// («Wrong Client Id.»); отображение — таблица в internal/protocol
// (protocol.CodeOf).
var ErrUnknownTenant = errors.New("арендатор не найден")

// ErrTenantRequired — арендаторов несколько, а запрос не предъявил ни
// clientId, ни известный Host: выбрать арендатора нельзя. Протокольный код —
// 4025 («Client Id is required.»).
var ErrTenantRequired = errors.New("арендатора не определить: нужен clientId")

// Secret — секрет арендатора: ключ подписи или секрет публикации. Тип
// существует ради NFR-22: во всех текстовых представлениях значение скрыто,
// настоящие байты отдаёт только Bytes.
type Secret string

const redacted = "[скрыто]"

// Bytes — байты строки секрета как есть, без hex-декодирования (FR-04).
func (s Secret) Bytes() []byte { return []byte(s) }

func (s Secret) Empty() bool { return s == "" }

// Format перехватывает fmt с любым глаголом — включая %d и %x, до которых
// String не дотянулся бы; String и GoString остаются для прямых вызовов,
// MarshalText закрывает slog-JSON и json.Marshal, LogValue — slog-атрибуты.
func (s Secret) Format(f fmt.State, _ rune) { fmt.Fprint(f, redacted) }

func (s Secret) String() string { return redacted }

func (s Secret) GoString() string { return redacted }

func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// Tenant — арендатор: портал, обслуживаемый процессом. Поля повторяют модель
// из ADR-0012; Algo может быть пустым до загрузки в реестр — реестр
// подставляет общий security.algo.
type Tenant struct {
	ID       string
	Name     string
	Key      Secret
	Algo     string
	Hosts    []string
	ClientID string
	Enabled  bool
	Limits   config.Limits

	// PublishAuth — способ защиты публикации обычного режима: network или
	// basic (ADR-0075). Источник отдаёт его как объявлен, пустым — если не
	// объявлен; реестр подставляет network единственному арендатору без поля.
	// В облачном режиме пуст: публикацию проверяет подпись (ADR-0076).
	PublishAuth string
	// PublishSecret — секрет публикации basic-арендатора: пароль Basic.
	PublishSecret Secret

	verifier *channel.Verifier

	// publisher — проверяющий подписи публикации облачного арендатора
	// (ADR-0076, п. 6): ключ и алгоритм арендатора без диагностического
	// ключа — security.test_key подпись публикации не проходит. Задан только
	// в облачном режиме: обычному арендатору публикацию защищает PublishAuth.
	publisher *channel.Verifier
}

// Verifier — проверяющий подписи этого арендатора; создаётся реестром при
// загрузке.
func (t *Tenant) Verifier() *channel.Verifier { return t.verifier }

// Source — источник списка арендаторов. Реализации: секции [[tenant]]
// конфигурации (здесь) и таблица tenants в БД (SQLSource поверх драйверов
// sqlite и sqldb).
type Source interface {
	Load(ctx context.Context) ([]Tenant, error)
}

// KeyResolver — определение арендатора запроса и, через него, ключа проверки
// подписи (NFR-11): за этой границей скрыт источник ключа, конфиг или БД.
// Known отвечает маршрутизатору, называет ли сегмент пути арендатора,
// включённого или отключённого (ADR-0078).
type KeyResolver interface {
	Resolve(ctx context.Context, sel Selector) (*Tenant, error)
	Known(id string) bool
}
