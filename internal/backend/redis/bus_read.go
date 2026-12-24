package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

type source interface {
	page(ctx context.Context, from string) ([]goredis.XMessage, error)
	wait(ctx context.Context, after string) error
	anchor(ctx context.Context) (position, error)
}

var errLost = errors.New("позиция в потоке шины не найдена: записи за ней могли пропасть")

func (b *Bus) run(ctx context.Context, src source, pos position, cause error, stream chan<- push.Envelope) {
	defer close(stream)

	attempt := 0
	for ctx.Err() == nil {
		if cause != nil {
			attempt++
			if attempt == 1 && !mark(ctx, stream, push.Envelope{Broken: true}) {
				return
			}
			delay := b.backoff(attempt)
			b.reportBreak(attempt, delay, cause)
			if !sleep(ctx, delay) {
				return
			}
			var resumed position
			if resumed, cause = b.resume(ctx, src, pos, stream); cause != nil {
				continue
			}
			pos, attempt = resumed, 0
		}
		pos, cause = b.follow(ctx, src, pos, stream)
	}
}

// XREAD только будит: XRANGE проверяет позицию и читает без окна разрыва.
// После тихого ожидания свежий якорь читают страницей: прямой переход
// на него пропустил бы вставленные перед ним сообщения.
func (b *Bus) follow(ctx context.Context, src source, pos position, stream chan<- push.Envelope) (position, error) {
	for {
		page, err := src.page(ctx, pos.id)
		if err != nil {
			return pos, err
		}
		after, ok := continues(pos, page)
		if !ok {
			return pos, fmt.Errorf("%w: позиция %s", errLost, pos.id)
		}
		for _, m := range after {
			if !b.deliver(ctx, m, stream) {
				return pos, ctx.Err()
			}
		}
		if len(after) > 0 {
			pos = positionOf(after[len(after)-1])
		}
		if len(after) == readCount {
			continue
		}
		switch err := src.wait(ctx, pos.id); {
		case errors.Is(err, goredis.Nil):
			if _, aerr := src.anchor(ctx); aerr != nil {
				return pos, aerr
			}
		case err != nil:
			return pos, err
		}
	}
}

func (b *Bus) deliver(ctx context.Context, m goredis.XMessage, stream chan<- push.Envelope) bool {
	env, _, anchor, err := entryOf(m)
	switch {
	case err != nil:
		b.log.Error("конверт с шины не разобран", slog.String("id", m.ID), slog.Any("error", err))
		return true
	case anchor, env.Origin == b.origin:
		return true
	}
	return mark(ctx, stream, env)
}

func (b *Bus) reportBreak(attempt int, delay time.Duration, cause error) {
	b.log.Error("связь с шиной потеряна",
		slog.Int("attempt", attempt),
		slog.Duration("retry_in", delay),
		slog.Any("error", cause))
	if b.onDisconnect != nil {
		b.onDisconnect(attempt, delay, cause)
	}
}

// Без потолка сдвига длительный сбой обнулил бы паузу.
func (b *Bus) backoff(attempt int) time.Duration {
	const maxShift = 32
	if attempt < 1 {
		attempt = 1
	}
	shift := min(attempt-1, maxShift)
	delay := b.delay << shift
	if delay <= 0 || delay > b.maxDelay {
		return b.maxDelay
	}
	return delay
}

func mark(ctx context.Context, stream chan<- push.Envelope, env push.Envelope) bool {
	select {
	case stream <- env:
		return true
	case <-ctx.Done():
		return false
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
