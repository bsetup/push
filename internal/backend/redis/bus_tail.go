package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

type tail struct {
	b *Bus
	c goredis.UniversalClient
}

func (t *tail) anchor(ctx context.Context) (position, error) {
	ctx, cancel := t.b.pool.op(ctx)
	defer cancel()
	values := map[string]any{fieldAnchor: t.b.anchorValue()}
	id, err := t.c.XAdd(ctx, t.b.entry(trimBelow(t.b.last.Load(), t.b.retention), values)).Result()
	if err != nil {
		return position{}, fmt.Errorf("якорь в потоке шины: %w", err)
	}
	t.b.advance(id)
	return positionOf(goredis.XMessage{ID: id, Values: values}), nil
}

func (t *tail) page(ctx context.Context, from string) ([]goredis.XMessage, error) {
	ctx, cancel := t.b.pool.op(ctx)
	defer cancel()
	page, err := t.c.XRangeN(ctx, t.b.stream, from, "+", readCount+1).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение потока шины: %w", err)
	}
	return page, nil
}

// go-redis ограничивает сокет меньшим из сроков контекста и XREAD + 10 с.
// Истёкший запас выявляет зависшую сеть без FIN.
func (t *tail) wait(ctx context.Context, after string) error {
	ctx, cancel := context.WithTimeout(ctx, t.b.readIdle+t.b.pool.opTimeout)
	defer cancel()
	start := time.Now()
	err := t.c.XRead(ctx, &goredis.XReadArgs{Streams: []string{t.b.stream, after}, Count: 1, Block: t.b.readIdle}).Err()
	if err == nil || errors.Is(err, goredis.Nil) {
		return err
	}
	return waitFailure(err, time.Since(start), t.b.readIdle)
}

// Повторы подключения могут истечь раньше чтения: это не молчание Redis.
func waitFailure(err error, waited, idle time.Duration) error {
	var (
		netErr net.Error
		opErr  *net.OpError
	)
	expired := errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
	dial := errors.As(err, &opErr) && opErr.Op == "dial"
	if expired && !dial && waited >= idle {
		return fmt.Errorf("ожидание записи потока шины: сервер не ответил дольше %s: %w", idle, err)
	}
	return fmt.Errorf("ожидание записи потока шины: %w", err)
}

// Approx дешевле точного порога: Redis снимает только целые узлы.
func (b *Bus) entry(below string, values map[string]any) *goredis.XAddArgs {
	return &goredis.XAddArgs{Stream: b.stream, MinID: below, Approx: true, Values: values}
}

// Номер отличает прежний якорь от нового после пересоздания потока.
func (b *Bus) anchorValue() string {
	return b.origin + " " + strconv.FormatUint(b.anchors.Add(1), 10)
}

// Максимум застрял бы после отката часов Redis и обрезал новый поток.
func (b *Bus) advance(id string) {
	if ms, ok := idMillis(id); ok {
		b.last.Store(ms)
	}
}
