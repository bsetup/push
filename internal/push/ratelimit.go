package push

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

type RateClass int

const (
	RatePub RateClass = iota
	RateSub
)

func (c RateClass) String() string {
	if c == RatePub {
		return "pub"
	}
	return "sub"
}

const defaultSweepAt = 1024

type rateKey struct {
	tenant string
	class  RateClass
	client string
}

// bucket восполняется по времени без горутины на каждый ключ.
type bucket struct {
	tokens float64
	at     time.Time

	fullAt time.Time
}

type limiter struct {
	now func() time.Time

	sweepAt int

	mu      sync.Mutex
	buckets map[rateKey]*bucket

	// next удваивает число переживших уборку корзин, чтобы не обходить
	// реестр под блокировкой на каждом новом ключе.
	next int

	sweeps int
}

func newLimiter(now func() time.Time) *limiter {
	if now == nil {
		now = time.Now
	}
	return &limiter{now: now, sweepAt: defaultSweepAt, buckets: map[rateKey]*bucket{}}
}

func (l *limiter) allow(k rateKey, rps, burst int) bool {
	if rps <= 0 {
		return true
	}
	if burst <= 0 {
		// Нулевая ёмкость заблокировала бы все запросы при заданном rps.
		burst = rps
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[k]
	switch {
	case ok:
		b.tokens = math.Min(float64(burst), b.tokens+now.Sub(b.at).Seconds()*float64(rps))
	default:
		if len(l.buckets) >= max(l.sweepAt, l.next) {
			l.sweep(now)
			l.next = 2 * len(l.buckets)
		}
		b = &bucket{tokens: float64(burst)}
		l.buckets[k] = b
	}

	allowed := b.tokens >= 1
	if allowed {
		b.tokens--
	}
	b.at = now
	b.fullAt = now.Add(time.Duration((float64(burst) - b.tokens) / float64(rps) * float64(time.Second)))
	return allowed
}

// Полная корзина эквивалентна новой и может быть удалена.
// sweep вызывается под блокировкой.
func (l *limiter) sweep(now time.Time) {
	l.sweeps++
	for k, b := range l.buckets {
		if !now.Before(b.fullAt) {
			delete(l.buckets, k)
		}
	}
}

func (l *limiter) sweepCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sweeps
}

func (l *limiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (c *Core) Allow(tn *tenant.Tenant, class RateClass, client string) error {
	if tn == nil {
		return errors.New("арендатор запроса не определён")
	}

	limits := c.limitsOf(tn)
	if !limits.RateLimitEnabled {
		return nil
	}

	rps, burst := rateThresholds(limits, class)
	if c.limiter.allow(rateKey{tenant: tn.ID, class: class, client: client}, rps, burst) {
		return nil
	}
	return fmt.Errorf("%w: арендатор %q, источник %s, маршрут %s", ErrTooManyRequests, tn.ID, client, class)
}

func rateThresholds(l config.Limits, class RateClass) (rps, burst int) {
	if class == RatePub {
		return l.RateLimitPubRPS, l.RateLimitPubBurst
	}
	return l.RateLimitSubRPS, l.RateLimitSubBurst
}
