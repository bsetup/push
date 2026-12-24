package redis

import (
	"context"
	"errors"
	"log/slog"
)

// Политика вытеснения Redis хранилища (ADR-0035, ADR-0081): allkeys-* —
// отказ. Её спрашивает каждое новое соединение клиента (policyCheck,
// policy.go), поэтому за Sentinel и в Redis Cluster проверку проходит и
// мастер после переключения; у реплики кластера — noteReplicaPolicy
// (ADR-0082). Обнаруженная при старте, политика — отказ сборки хранилища;
// обнаруженная позже — отказ каждой операции до перезапуска: работать на
// таком Redis нельзя, а Redis, отказавший при старте или после, — та же
// неработоспособная конфигурация. Недоступный при старте Redis старт не
// останавливает: проверка пройдёт при первой удачной связи, а до неё
// операции и /readyz отказывают.
//
// Шине и присутствию отказ не нужен: ключа, потеря которого ломала бы порядок
// молча, у них нет. Вытесненную метку присутствия не отличить от метки,
// протухшей до срока. Вытесненный поток шины ловит проверка непрерывности
// (Resync), а каждое вытеснение стоит волны переподключений, поэтому шина о
// политике allkeys-* предупреждает (bus_policy.go, ADR-0080).

// errEvictingPolicy — Redis вытесняет любые ключи под давлением памяти, и
// ключ счётчика mid в их числе: выдача начиналась бы заново с единицы, и
// новые mid оказывались бы меньше уже разосланных курсоров (FR-32).
var errEvictingPolicy = errors.New("вытеснение любых ключей Redis под давлением памяти уносит и счётчик mid")

// evictingPolicyError — отказ политики allkeys-* с её именем. Не обёртка: отказ
// OnConnect go-redis отдаёт операции, сняв с него одну обёртку
// (initPooledConn, v9.23.0), и от «maxmemory-policy = …» остался бы голый
// errEvictingPolicy. errors.Is узнаёт его методом Is.
type evictingPolicyError struct{ policy string }

func (e evictingPolicyError) Error() string {
	return "maxmemory-policy = " + e.policy + ": " + errEvictingPolicy.Error() +
		" — нужна noeviction или volatile-* (site/content/docs/deployment/redis.md)"
}

func (evictingPolicyError) Is(target error) bool { return target == errEvictingPolicy }

// notePolicy — решение хранилища по политике вытеснения нового соединения
// (policyCheck). allkeys-* — отказ соединению, запомненный до перезапуска.
// Политику, которую Redis не отдал (CONFIG запрещён списком доступа или
// переименован, как у облачных Redis, незнакомый ответ управляемого Redis
// или прокси — evictionPolicy), проверить остаётся эксплуатанту
// (site/content/docs/deployment/redis.md): работа идёт, а предупреждение пишется о каждом
// новом ответе — и после переключения на мастер, который политику не
// отдаёт. Отказ связи — отказ соединению: без ответа о политике соединение
// не используется. Отказ соединению операция получает раньше отправки своей
// команды, и скрипт партии считает его определённым (classify).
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

// refusal — отказ политики, запомненный до перезапуска, или nil.
func (s *Store) refusal() error {
	if p := s.refused.Load(); p != nil {
		return *p
	}
	return nil
}

// begin открывает одну операцию хранилища: срок store.op_timeout, если
// политика вытеснения Redis ещё не отвергнута.
func (s *Store) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := s.refusal(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := s.pool.op(ctx)
	return ctx, cancel, nil
}

// start — первая связь при сборке хранилища: соединение спросит политику
// вытеснения.
func (s *Store) start(ctx context.Context) error {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	return s.started(s.client.Ping(ctx).Err())
}

// started — решение по первой связи: политика allkeys-* — отказ сборки,
// недоступность — запись в лог (ADR-0035).
func (s *Store) started(err error) error {
	if err == nil || errors.Is(err, errEvictingPolicy) {
		return err
	}
	s.log.Error("хранилище недоступно при старте: процесс запускается, проверка политики вытеснения пройдёт "+
		"при первой удачной связи", slog.String("port", "хранилище"), slog.Any("error", err))
	return nil
}

// replicaEvictingError — отказ соединению с репликой, вытесняющей любые ключи.
// Не errEvictingPolicy: отказ хранилищу он не запоминает (noteReplicaPolicy).
type replicaEvictingError struct{ policy string }

func (e replicaEvictingError) Error() string {
	return "реплика Redis с maxmemory-policy = " + e.policy + ": после её повышения хранилище откажет — " +
		"нужна noeviction или volatile-* (site/content/docs/deployment/redis.md)"
}

// noteReplicaPolicy — решение хранилища по политике реплики (policyCheck).
// Запись идёт только на мастер, и allkeys-* у реплики — не отказ хранилищу:
// оно работает, а соединение с такой репликой отвергается. Соединение,
// открытое к реплике, после её повышения возило бы запись на мастер, политику
// которого никто не проверил; отвергнутое — сменит новое, и его проверка
// встретит мастера с allkeys-* отказом хранилища (notePolicy). Отказ этому
// соединению определённый: команда, ради которой оно открывалось, не уходила.
// Прочие ответы — как у мастера.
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
