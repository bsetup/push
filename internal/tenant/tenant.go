package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

var ErrUnknownTenant = errors.New("арендатор не найден")

var ErrTenantRequired = errors.New("арендатора не определить: нужен clientId")

// Secret скрывает значение в текстовых представлениях; Bytes отдаёт его как есть.
type Secret string

const redacted = "[скрыто]"

// Bytes не выполняет hex-декодирование (FR-04).
func (s Secret) Bytes() []byte { return []byte(s) }

func (s Secret) Empty() bool { return s == "" }

// Format скрывает секрет и для глаголов fmt, не вызывающих String.
func (s Secret) Format(f fmt.State, _ rune) { fmt.Fprint(f, redacted) }

func (s Secret) String() string { return redacted }

func (s Secret) GoString() string { return redacted }

func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

type Tenant struct {
	ID       string
	Name     string
	Key      Secret
	Algo     string
	Hosts    []string
	ClientID string
	Enabled  bool
	Limits   config.Limits

	PublishAuth string

	PublishSecret Secret

	verifier *channel.Verifier

	publisher *channel.Verifier
}

func (t *Tenant) Verifier() *channel.Verifier { return t.verifier }

type Source interface {
	Load(ctx context.Context) ([]Tenant, error)
}

type KeyResolver interface {
	Resolve(ctx context.Context, sel Selector) (*Tenant, error)
	Known(id string) bool
}
