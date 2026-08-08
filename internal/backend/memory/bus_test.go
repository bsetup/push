package memory

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Локальная шина никому не доставляет — и это не заглушка на будущее, а
// рабочий драйвер пресета standalone: инстанс один, собственным соединениям
// сообщение уже разослал hub, а других инстансов нет.
func TestLocalBusPublishReachesNobody(t *testing.T) {
	b := NewBus()
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на локальную шину обязана открываться")

	require.NoErrorf(t, b.Publish(t.Context(), push.Envelope{Origin: "host-1-1-abcd", Tenant: "portal-a"}),
		"публикация в локальную шину обязана проходить без ошибки")

	select {
	case env := <-stream:
		t.Fatalf("локальная шина вернула конверт %q самой себе: доставку локальным соединениям делает hub", env.Origin)
	case <-time.After(50 * time.Millisecond):
	}
}

// Поток конвертов закрывается вместе с контекстом: цикл приёма в ядре
// завершается по закрытию канала, а не по отдельному сигналу.
func TestLocalBusStreamClosesWithContext(t *testing.T) {
	b := NewBus()
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := b.Subscribe(ctx)
	require.NoErrorf(t, err, "подписка на локальную шину обязана открываться")

	cancel()

	require.Eventuallyf(t, func() bool {
		select {
		case _, ok := <-stream:
			return !ok
		default:
			return false
		}
	}, time.Second, time.Millisecond, "отмена контекста обязана закрывать поток конвертов")
}
