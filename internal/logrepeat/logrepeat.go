package logrepeat

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const DefaultWindow = time.Minute

// Ключи сверх maxKeys делят окно others, ограничивая память и поток записей.
const maxKeys = 1024

// Repeats допускает nil: тогда запись не прореживается.
type Repeats struct {
	window time.Duration
	now    func() time.Time

	mu   sync.Mutex
	keys map[string]*state

	others state

	// Уборка чаще окна не освободит ключи, созданные после предыдущего прохода.
	swept  time.Time
	sweeps int
}

type state struct {
	until      time.Time
	suppressed int
}

func New(window time.Duration, now func() time.Time) *Repeats {
	if window <= 0 {
		window = DefaultWindow
	}
	if now == nil {
		now = time.Now
	}
	return &Repeats{window: window, now: now, keys: map[string]*state{}}
}

func (r *Repeats) Log(ctx context.Context, log *slog.Logger, level slog.Level, key, msg string, attrs ...slog.Attr) {
	if !log.Enabled(ctx, level) {
		return
	}
	pass, suppressed := r.allow(key)
	if !pass {
		return
	}
	if suppressed > 0 {
		// Ограничение capacity не даёт append изменить массив вызывающего.
		attrs = append(attrs[:len(attrs):len(attrs)], slog.Int("suppressed", suppressed))
	}
	log.LogAttrs(ctx, level, msg, attrs...)
}

func (r *Repeats) allow(key string) (bool, int) {
	if r == nil {
		return true, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	s, ok := r.keys[key]
	if !ok {
		s = r.admit(key, now)
	}
	if now.Before(s.until) {
		s.suppressed++
		return false, 0
	}
	suppressed := s.suppressed
	s.until, s.suppressed = now.Add(r.window), 0
	return true, suppressed
}

// admit вызывается под r.mu.
func (r *Repeats) admit(key string, now time.Time) *state {
	if len(r.keys) >= maxKeys && !now.Before(r.swept.Add(r.window)) {
		r.sweep(now)
	}
	if len(r.keys) >= maxKeys {
		return &r.others
	}
	s := &state{}
	r.keys[key] = s
	return s
}

// sweep вызывается под r.mu.
func (r *Repeats) sweep(now time.Time) {
	r.swept = now
	r.sweeps++
	for key, s := range r.keys {
		if !now.Before(s.until) {
			delete(r.keys, key)
		}
	}
}

func (r *Repeats) passes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sweeps
}

func (r *Repeats) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.keys)
}
