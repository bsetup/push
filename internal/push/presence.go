package push

import (
	"context"
	"time"

	"bsetup-push/internal/channel"
)

// Presence хранит одну метку на канал с приватным и публичным ключами;
// Online запрашивает ключ, выбранный вызывающим.
type Presence interface {
	// Touch отмечает все каналы соединения (ADR-0009); срок метки —
	// online_ttl + online_delta.
	Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error

	// Online возвращает результаты в порядке запроса; недоступность
	// драйвера возвращается ошибкой, а не списком офлайн-каналов.
	Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error)

	PublishStats(ctx context.Context, s ProcessStats) error

	// Processes удаляет истёкшие записи при чтении.
	Processes(ctx context.Context) ([]ProcessStats, error)

	// RemoveStats не считает отсутствие записи ошибкой.
	RemoveStats(ctx context.Context, uid string) error
}

type ProcessStats struct {
	UID string

	PID int
	// At — время последней публикации записи.
	At time.Time

	Version string
	// Channels — число каналов с локальными подписчиками.
	Channels int

	Websockets int
	Pollings   int
	// ClusterMode — эффективный Bus не local.
	ClusterMode bool
}
