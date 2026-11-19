// Package logrepeat прореживает повторяющиеся записи журнала об отказах.
// Первая запись ключа проходит и открывает окно; повторы того же ключа внутри
// окна не пишутся, а считаются, и первая запись следующего окна называет их
// число атрибутом suppressed.
//
// Журнал получает одну запись на окно, а метрика считает каждый отказ: поток
// однотипных событий (отказ хранилища на каждую публикацию, отброшенные
// конверты шины, запросы протокола v5, неканонические пути от сканера,
// сообщения go-redis) иначе утопил бы остальные записи. Счётчик видит каждый
// отказ, поэтому прореживание журнала не делает отказ молчаливым (NFR-13).
// Механизм один на все потоки отказов; каждый компонент держит свой
// прореживатель.
package logrepeat

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultWindow — окно прореживания по умолчанию. Ключа конфигурации у окна
// нет: оно влияет только на читаемость журнала, а счёт каждого события ведут
// метрики.
const DefaultWindow = time.Minute

// maxKeys — сколько ключей прореживатель помнит. Ключи у потребителей
// ограничены по построению (маршрут, арендатор, строка формата), предел —
// страховка: ключи сверх него делят общее окно others и прореживаются вместе,
// так что память не растёт, а журнал не засыпается.
const maxKeys = 1024

// Repeats — прореживатель записей. Нулевой указатель — рабочее значение: такой
// прореживатель пишет каждую запись.
type Repeats struct {
	window time.Duration
	now    func() time.Time

	mu   sync.Mutex
	keys map[string]*state

	// others — общее окно ключей, которым не нашлось места в keys.
	others state

	// swept — время последней уборки, sweeps — число её проходов (нужно
	// тесту). Заполненная таблица убирается не чаще раза в окно: ключ,
	// заведённый после прошлой уборки, окна не исчерпал, и проход по всей
	// таблице на каждый новый ключ ничего бы не освобождал.
	swept  time.Time
	sweeps int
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
// иначе только считает её. Запись уровня, отключённого у логгера, не
// считается и окна не открывает.
func (r *Repeats) Log(ctx context.Context, log *slog.Logger, level slog.Level, key, msg string, attrs ...slog.Attr) {
	if !log.Enabled(ctx, level) {
		return
	}
	pass, suppressed := r.allow(key)
	if !pass {
		return
	}
	if suppressed > 0 {
		// Полное выражение среза: атрибуты принадлежат вызывающему (attrs...), и
		// append в их запас ёмкости записал бы число подавленных в его массив.
		attrs = append(attrs[:len(attrs):len(attrs)], slog.Int("suppressed", suppressed))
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

// admit заводит окно нового ключа, а при заполненной таблице отдаёт общее
// окно others. Вызывается под r.mu.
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

// sweep забывает ключи, чьи окна закончились: такой ключ на следующей записи
// всё равно прошёл бы. Счёт подавленных у них теряется, его хранят метрики.
// Вызывается под r.mu.
func (r *Repeats) sweep(now time.Time) {
	r.swept = now
	r.sweeps++
	for key, s := range r.keys {
		if !now.Before(s.until) {
			delete(r.keys, key)
		}
	}
}

// passes — число проходов уборки; нужно тесту на её цену.
func (r *Repeats) passes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sweeps
}

// size — число запомненных ключей; нужно тесту на ограниченность памяти.
func (r *Repeats) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.keys)
}
