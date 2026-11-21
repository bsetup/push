package redis

import (
	"context"
	"log/slog"

	"bsetup-push/internal/push"
)

// Восстановление чтения после разрыва (ADR-0080): пропущенное за разрыв
// дочитывается от позиции и уходит в поток одной отметкой Resumed, а без
// доказанной непрерывности — отметка Resync и новая позиция-якорь.

// resume дочитывает поток от позиции pos страницами (backlog.take) и ставит
// отметку: Resumed с пропущенным, если непрерывность доказана и пачка не
// больше потолка, иначе Resync. Отвечает новой позицией; отказ чтения —
// разрыв продолжается, и следующая попытка начнёт с той же pos.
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

// resync ставит новую позицию — свой якорь — и отметку Resync: пропущенное за
// разрыв не дочитано, и что делать с соединениями, решает ядро (peers.go,
// ADR-0044). Записи между старой позицией и якорем не отдаются. Запись
// журнала — раньше отметки: причина в журнале встаёт перед записью ядра о
// снятых соединениях.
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
