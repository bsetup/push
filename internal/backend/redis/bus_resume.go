package redis

import (
	"context"
	"log/slog"

	"bsetup-push/internal/push"
)

func (b *Bus) resume(ctx context.Context, src source, pos position, stream chan<- push.Envelope) (position, error) {
	if pos.id == "" {
		return b.resync(ctx, src, stream, "позиции в потоке нет: подписка не установилась")
	}
	bl := &backlog{origin: b.origin, limit: b.replay}
	for {
		page, err := src.page(ctx, pos.id)
		if err != nil {
			return position{}, err
		}
		next, verdict, bad := bl.take(pos, page)
		for _, err := range bad {
			b.log.Error("конверт с шины не разобран", slog.Any("error", err))
		}
		switch verdict {
		case pageLost:
			return b.resync(ctx, src, stream, "позиция в потоке не найдена: поток стёрт, вытеснен или обрезан за неё")
		case pageOver:
			return b.resync(ctx, src, stream, "пропущенного за разрыв больше потолка пачки")
		case pageEnd:
			b.log.Info("подписка на шину восстановлена", slog.Int("missed", len(bl.envs)))
			if !mark(ctx, stream, push.Envelope{Resumed: true, Missed: bl.envs}) {
				return position{}, ctx.Err()
			}
			return next, nil
		case pageMore:
			pos = next
		}
	}
}

// Запись о причине должна опередить сообщение ядра о снятии соединений.
func (b *Bus) resync(ctx context.Context, src source, stream chan<- push.Envelope, reason string) (position, error) {
	pos, err := src.anchor(ctx)
	if err != nil {
		return position{}, err
	}
	b.log.Warn("непрерывность потока шины не доказана: пропущенное за разрыв не дочитано",
		slog.String("reason", reason))
	if !mark(ctx, stream, push.Envelope{Resync: true}) {
		return position{}, ctx.Err()
	}
	return pos, nil
}
