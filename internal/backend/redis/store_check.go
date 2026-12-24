package redis

import (
	"context"
	"errors"
	"log/slog"
)

// allkeys-* запрещён для хранилища: потеря счётчика нарушит порядок mid.
// Шина обнаруживает потерю потока через Resync (ADR-0080, ADR-0081).

var errEvictingPolicy = errors.New("вытеснение любых ключей Redis под давлением памяти уносит и счётчик mid")

// evictingPolicyError не обёртка: OnConnect go-redis снимает одну
// обёртку и иначе теряется имя политики (initPooledConn, v9.23.0).
type evictingPolicyError struct{ policy string }

func (e evictingPolicyError) Error() string {
	return "maxmemory-policy = " + e.policy + ": " + errEvictingPolicy.Error() +
		" — нужна noeviction или volatile-* (site/content/docs/deployment/redis.md)"
}

func (evictingPolicyError) Is(target error) bool { return target == errEvictingPolicy }

// Если политика скрыта, её проверяет оператор, а соединение допускается.
// Отказ соединения происходит до отправки команды, поэтому classify
// считает его определённым.
func (s *Store) notePolicy(policy string, err error, fresh bool) error {
	switch {
	case errors.Is(err, errPolicyHidden):
		if fresh {
			s.log.Warn("политика вытеснения Redis не проверена: CONFIG GET недоступен; "+
				"при maxmemory-policy allkeys-* ключ счётчика mid будет вытеснен",
				slog.Any("error", err))
		}
		return nil
	case err != nil:
		return err
	case evictsAny(policy):
		var refusal error = evictingPolicyError{policy}
		s.refused.CompareAndSwap(nil, &refusal)
		return refusal
	}
	return nil
}

func (s *Store) refusal() error {
	if p := s.refused.Load(); p != nil {
		return *p
	}
	return nil
}

func (s *Store) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := s.refusal(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := s.pool.op(ctx)
	return ctx, cancel, nil
}

func (s *Store) start(ctx context.Context) error {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	return s.started(s.client.Ping(ctx).Err())
}

func (s *Store) started(err error) error {
	if err == nil || errors.Is(err, errEvictingPolicy) {
		return err
	}
	s.log.Error("хранилище недоступно при старте: процесс запускается, проверка политики вытеснения пройдёт "+
		"при первой удачной связи", slog.String("port", "хранилище"), slog.Any("error", err))
	return nil
}

type replicaEvictingError struct{ policy string }

func (e replicaEvictingError) Error() string {
	return "реплика Redis с maxmemory-policy = " + e.policy + ": после её повышения хранилище откажет — " +
		"нужна noeviction или volatile-* (site/content/docs/deployment/redis.md)"
}

// noteReplicaPolicy отвергает вытесняющую реплику: после её повышения
// новое соединение проверит политику уже как мастера (ADR-0082).
func (s *Store) noteReplicaPolicy(policy string, err error, fresh bool) error {
	if err != nil || !evictsAny(policy) {
		return s.notePolicy(policy, err, fresh)
	}
	if fresh {
		s.log.Warn("реплика Redis хранилища вытесняет любые ключи: соединения с ней отвергаются, а после её "+
			"повышения хранилище откажет", slog.String("policy", policy),
			slog.String("advice", "noeviction или volatile-* на каждом узле (site/content/docs/deployment/redis.md)"))
	}
	return replicaEvictingError{policy}
}
