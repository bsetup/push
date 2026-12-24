package memory

import (
	"context"

	"bsetup-push/internal/push"
)

// Bus — локальная шина, драйвер local. Пересылать между инстансами некому:
// пресет standalone поднимает один процесс, а своим соединениям сообщение уже
// разослал hub — шина нужна только чтобы известить остальных
// (site/content/docs/architecture/state.md §3.1, docs/development/layout.md §3).
//
// Пустая реализация здесь честнее ветки «если шина локальная — не публиковать»
// в ядре: ядро одинаково публикует всегда, а разница между режимами остаётся
// разницей драйверов (ADR-0003).
type Bus struct{}

func NewBus() *Bus { return &Bus{} }

// Close существует ради единообразия драйверов.
func (b *Bus) Close() error { return nil }

// Ping отвечает на вопрос /readyz о доступности порта: локальная шина
// недоступной не бывает.
func (b *Bus) Ping(context.Context) error { return nil }

// Publish принимает конверты и не делает с ними ничего.
func (b *Bus) Publish(ctx context.Context, _ ...push.Envelope) error { return ctx.Err() }

// Subscribe отдаёт поток, в который никто никогда не пишет. Закрывается он
// вместе с контекстом: цикл приёма в ядре завершается по закрытию канала, и
// отдельный сигнал остановки ему не нужен.
func (b *Bus) Subscribe(ctx context.Context) (<-chan push.Envelope, error) {
	stream := make(chan push.Envelope)
	go func() {
		<-ctx.Done()
		close(stream)
	}()
	return stream, nil
}
