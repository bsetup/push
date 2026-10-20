// Package logrepeat прореживает повторяющиеся записи журнала об отказах.
// Первая запись ключа проходит и открывает окно; повторы того же ключа внутри
// окна не пишутся, а считаются, и первая запись следующего окна называет их
// число атрибутом suppressed.
//
// Механизм один на весь процесс (шаг 23): отказ хранилища на каждую
// публикацию, отброшенные конверты шины, запросы протокола v5, неканонические
// пути от сканера и сообщения go-redis прореживаются одинаково. Метрики не
// прореживаются никогда — каждое событие считает счётчик, а журнал остаётся
// читаемым и при долгом отказе (NFR-13, NFR-14).
package logrepeat

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultWindow — окно прореживания: не больше одной записи ключа в минуту.
// Ключа конфигурации у окна нет: оно задаёт читаемость журнала, а не
// поведение сервера, и счёт каждого события ведут метрики.
const DefaultWindow = time.Minute

// maxKeys — сколько ключей прореживатель помнит. Ключи у потребителей
// ограничены по построению (маршрут, арендатор, строка формата), предел —
// страховка: ключ сверх него пишется без прореживания, а не копит память.
const maxKeys = 1024

// Repeats — прореживатель записей. Нулевой указатель — рабочее значение: такой
// прореживатель пишет каждую запись.
type Repeats struct {
	window time.Duration
	now    func() time.Time

	mu   sync.Mutex
	keys map[string]*state
}

// state — окно одного ключа.
type state struct {
	until      time.Time
	suppressed int
}

// New собирает прореживатель с окном window; now — часы, nil означает
// time.Now. Неположительное окно — DefaultWindow.
func New(window time.Duration, now func() time.Time) *Repeats {
	if window <= 0 {
		window = DefaultWindow
	}
	if now == nil {
		now = time.Now
	}
	return &Repeats{window: window, now: now, keys: map[string]*state{}}
}

// Log пишет запись уровнем level, если ключ key в текущем окне ещё не писался;
// иначе только считает её. Уровень, отключённый у логгера, не считается вовсе.
func (r *Repeats) Log(ctx context.Context, log *slog.Logger, level slog.Level, key, msg string, attrs ...slog.Attr) {
	if !log.Enabled(ctx, level) {
		return
	}
	pass, suppressed := r.allow(key)
	if !pass {
		return
	}
	if suppressed > 0 {
		attrs = append(attrs, slog.Int("suppressed", suppressed))
	}
	log.LogAttrs(ctx, level, msg, attrs...)
}

// allow решает, проходит ли запись ключа, и отдаёт число подавленных с
// прошлой прошедшей записи.
func (r *Repeats) allow(key string) (bool, int) {
	if r == nil {
		return true, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if s, ok := r.keys[key]; ok {
		if now.Before(s.until) {
			s.suppressed++
			return false, 0
		}
		suppressed := s.suppressed
		s.until, s.suppressed = now.Add(r.window), 0
		return true, suppressed
	}

	if len(r.keys) >= maxKeys {
		r.sweep(now)
	}
	if len(r.keys) < maxKeys {
		r.keys[key] = &state{until: now.Add(r.window)}
	}
	return true, 0
}

// sweep забывает ключи, чьи окна закончились: такой ключ на следующей записи
// всё равно прошёл бы. Счёт подавленных у них теряется — его хранят метрики.
// Вызывается под r.mu.
func (r *Repeats) sweep(now time.Time) {
	for key, s := range r.keys {
		if !now.Before(s.until) {
			delete(r.keys, key)
		}
	}
}

// size — число запомненных ключей; нужно тесту на ограниченность памяти.
func (r *Repeats) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.keys)
}
