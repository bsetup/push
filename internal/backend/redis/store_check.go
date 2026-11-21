package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Подготовка хранилища к работе (ADR-0035): связь и проверка политики
// вытеснения. Недоступный при старте Redis старт не останавливает: проверка
// пройдёт при первой удачной связи, а до неё операции и /readyz отказывают.
// Политика allkeys-* — отказ при старте; обнаруженная позже, она отказывает
// каждой операции до перезапуска: работать на таком Redis нельзя.
//
// Шине и присутствию отказ не нужен: ключа, потеря которого ломала бы порядок
// молча, у них нет. Вытесненную метку присутствия не отличить от метки,
// протухшей до срока. Вытесненный поток шины ловит проверка непрерывности
// (Resync), а каждое вытеснение стоит волны переподключений, поэтому шина о
// политике allkeys-* предупреждает (bus_policy.go, ADR-0080). Разбор ответа
// Redis у шины и хранилища общий (policy.go).

// errPreparing — подготовка уже идёт в другой операции.
var errPreparing = errors.New("связь с Redis устанавливается")

// errEvictingPolicy — Redis вытесняет любые ключи под давлением памяти, и
// ключ счётчика mid в их числе: выдача начиналась бы заново с единицы, и
// новые mid оказывались бы меньше уже разосланных курсоров (FR-32).
var errEvictingPolicy = errors.New("вытеснение любых ключей Redis под давлением памяти уносит и счётчик mid")

// gate — подготовка хранилища, исполняемая один раз при первой удачной связи.
type gate struct {
	mu      sync.Mutex
	ready   atomic.Bool
	refused error
}

// pass пропускает операцию, если хранилище готово, иначе пытается его
// подготовить; отказ политики запоминается.
func (s *Store) pass(ctx context.Context) error {
	g := &s.gate
	if g.ready.Load() {
		return nil
	}
	if !g.mu.TryLock() {
		return errPreparing
	}
	defer g.mu.Unlock()
	if g.ready.Load() {
		return nil
	}
	if g.refused != nil {
		return g.refused
	}
	err := s.prepare(ctx)
	switch {
	case err == nil:
		g.ready.Store(true)
	case errors.Is(err, errEvictingPolicy):
		g.refused = err
	}
	return err
}

// prepare проверяет связь и политику вытеснения. Если политику спросить нельзя
// (CONFIG запрещён списком доступа или переименован, как у облачных Redis),
// работа продолжается с предупреждением: проверить политику остаётся
// эксплуатанту (docs/deployment.md §2.4).
func (s *Store) prepare(ctx context.Context) error {
	if err := s.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("связь с Redis: %w", err)
	}
	policy, err := evictionPolicy(ctx, s.client)
	switch {
	case errors.Is(err, errPolicyHidden):
		s.log.Warn("политика вытеснения Redis не проверена: CONFIG GET недоступен; "+
			"при maxmemory-policy allkeys-* ключ счётчика mid будет вытеснен",
			slog.Any("error", err))
		return nil
	case err != nil:
		return fmt.Errorf("связь с Redis: %w", err)
	case evictsAny(policy):
		return fmt.Errorf("maxmemory-policy = %s: %w — нужна noeviction или volatile-* (docs/deployment.md §2.4)",
			policy, errEvictingPolicy)
	}
	return nil
}

// begin открывает одну операцию хранилища: срок store.op_timeout и
// готовность.
func (s *Store) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := s.pool.op(ctx)
	if err := s.pass(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}

// start — подготовка при сборке хранилища. Политика вытеснения даёт отказ,
// недоступность — запись в лог.
func (s *Store) start(ctx context.Context) error {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	err := s.pass(ctx)
	if err == nil || errors.Is(err, errEvictingPolicy) {
		return err
	}
	s.log.Error("хранилище недоступно при старте: процесс запускается, проверка политики вытеснения пройдёт "+
		"при первой удачной связи", slog.String("port", "хранилище"), slog.Any("error", err))
	return nil
}
