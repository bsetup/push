package memory

import (
	"context"

	"bsetup-push/internal/push"
)

// Bus не пересылает локальные сообщения: своим их уже доставил hub.
type Bus struct{}

func NewBus() *Bus { return &Bus{} }

func (b *Bus) Close() error { return nil }

func (b *Bus) Ping(context.Context) error { return nil }

func (b *Bus) Publish(ctx context.Context, _ ...push.Envelope) error { return ctx.Err() }

// Закрытие потока по отмене завершает цикл Core.Consume.
func (b *Bus) Subscribe(ctx context.Context) (<-chan push.Envelope, error) {
	stream := make(chan push.Envelope)
	go func() {
		<-ctx.Done()
		close(stream)
	}()
	return stream, nil
}
