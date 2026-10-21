// Package tenant — модель арендатора и разрешение арендатора запроса
// (ADR-0012): один процесс обслуживает несколько порталов, арендатор
// определяется по clientId из query, иначе по заголовку Host, иначе —
// единственный (FR-41, FR-42). Ключ проверки подписи скрыт за интерфейсом
// KeyResolver (NFR-11).
package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

// ErrUnknownTenant — предъявленный clientId или Host не принадлежит ни одному
// включённому арендатору. Протокольный код — 4036 («Wrong Client Id.»);
// отображение живёт одной таблицей в internal/protocol (protocol.CodeOf).
var ErrUnknownTenant = errors.New("арендатор не найден")

// ErrTenantRequired — арендаторов несколько, а запрос не предъявил ни
// clientId, ни известный Host: выбрать арендатора нельзя. Протокольный код —
// 4025 («Client Id is required.»).
var ErrTenantRequired = errors.New("арендатора не определить: нужен clientId")

// Secret — ключ подписи. Тип существует ради NFR-22: во всех текстовых
// представлениях значение скрыто, настоящие байты отдаёт только Bytes.
type Secret string

const redacted = "[скрыто]"

// Bytes — байты строки ключа как есть, без hex-декодирования (FR-04).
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

	verifier *channel.Verifier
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

// KeyResolver — разрешение арендатора запроса и, через него, ключа проверки
// подписи (NFR-11): источник ключа — конфиг или БД — скрыт за этой границей.
type KeyResolver interface {
	Resolve(ctx context.Context, clientID, host string) (*Tenant, error)
}
