package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

const (
	// Повтор отправки ограничен меньшей паузой, чтобы очередь быстрее разгружалась после подъёма шины.
	defaultBusRetryDelay    = 100 * time.Millisecond
	defaultBusRetryMaxDelay = 5 * time.Second
)

type publishPanicError struct {
	value any
	stack string
}

func (p *publishPanicError) Error() string {
	return fmt.Sprintf("паника при публикации на шину: %v", p.value)
}

type sendOutcome int

const (
	sendOK sendOutcome = iota
	sendPanicked
	sendRefused
	sendAbandoned
)

// Отказ драйвера считается один раз на пачку, повторные попытки — отдельно.
func (c *Core) send(tenantID string, batch []Envelope) (sendOutcome, error) {
	delay := c.busRetryDelay
	for attempt := 1; ; attempt++ {
		err := c.attempt(batch)
		if err == nil {
			return sendOK, nil
		}
		if attempt == 1 && !c.stopping() {
			c.metrics.DriverFailed(DriverBus, busOpPublish)
		}
		var panicked *publishPanicError
		switch {
		case errors.As(err, &panicked):
			return sendPanicked, err
		case errors.Is(err, ErrUnsendable):
			return sendRefused, err
		case c.stopping():
			return sendAbandoned, err
		}
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-publish/"+tenantID,
			"публикация на шину не удалась, пачка будет отправлена повторно", slog.String("tenant", tenantID),
			slog.Int("envelopes", len(batch)), slog.Duration("delay", delay), slog.Any("error", err))
		if !c.pause(delay) {
			return sendAbandoned, err
		}
		c.metrics.BusRetried()
		delay = nextBusRetryPause(delay, c.busRetryMaxDelay)
	}
}

func (c *Core) attempt(batch []Envelope) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = &publishPanicError{value: p, stack: stack()}
		}
	}()
	ctx, cancel := c.attemptContext()
	defer cancel()
	return c.bus.Publish(ctx, batch...)
}

// go-redis может дочитывать сокет после отмены, поэтому Drain не ждёт попытку.
func (c *Core) attemptContext() (context.Context, context.CancelFunc) {
	if c.busTimeout <= 0 {
		return context.WithCancel(c.halt)
	}
	return context.WithTimeout(c.halt, c.busTimeout)
}

func (c *Core) pause(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-c.halt.Done():
		return false
	}
}

func (c *Core) stopping() bool { return c.halt.Err() != nil }

// Счётчик обновляется до записи, чтобы наблюдавший запись видел и счёт.
func (c *Core) unsent(tenantID string, outcome sendOutcome, envelopes int, cause error) {
	switch outcome {
	case sendPanicked:
		c.metrics.BusUnsent(BusUnsentPanic, envelopes)
		p := panicOf(cause)
		c.log.Error("публикация на шину упала с паникой",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes),
			slog.String("panic", fmt.Sprint(p.value)), slog.String("stack", p.stack))
	case sendRefused:
		c.metrics.BusUnsent(BusUnsentRefused, envelopes)
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-refused/"+tenantID,
			"пачка не отправлена на шину: драйвер её отверг, повтор не поможет",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendAbandoned:
		c.metrics.BusUnsent(BusUnsentShutdown, envelopes)
		c.log.Error(abandonedRecord,
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendOK:
	}
}

// Позднюю панику надо записать со стеком, даже когда остановка уже посчитала сброс.
func (c *Core) lateOutcome(tenantID string, outcome sendOutcome, envelopes int, cause error) {
	switch outcome {
	case sendPanicked:
		p := panicOf(cause)
		c.log.Error("публикация на шину упала с паникой после срока остановки: пачка уже посчитана сброшенной",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes),
			slog.String("panic", fmt.Sprint(p.value)), slog.String("stack", p.stack))
	case sendRefused:
		c.log.Error("пачка отвергнута драйвером после срока остановки: она уже посчитана сброшенной",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendOK, sendAbandoned:
	}
}

func panicOf(cause error) *publishPanicError {
	p := &publishPanicError{value: cause}
	errors.As(cause, &p)
	return p
}

const abandonedRecord = "конверты не отправлены на шину: срок остановки вышел, шина не принимает"

func nextBusRetryPause(prev, ceiling time.Duration) time.Duration { return min(2*prev, ceiling) }
