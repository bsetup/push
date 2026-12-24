package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	goredis "github.com/redis/go-redis/v9"
)

// Политика вытеснения Redis (maxmemory-policy): вопрос, разбор ответа и
// проверка на новом соединении общие у хранилища и шины, а решение у каждого
// своё. Хранилищу allkeys-* — отказ: вытесненный счётчик mid ломает порядок
// молча (store_check.go). Шине — предупреждение: вытесненный поток ловит
// проверка непрерывности (bus_policy.go, ADR-0080). Присутствию политика
// безразлична, и его клиент её не спрашивает.
//
// Политика спрашивается на каждом новом соединении клиента (OnConnect
// go-redis), а не один раз на процесс (ADR-0081). За Sentinel мастер после
// переключения — другой сервер со своей политикой: политика — настройка
// узла, и репликой она не передаётся. О переключении драйвер узнаёт только по
// новым соединениям: пул клиента failover go-redis обновляет сам. У одного
// узла так же замечается Redis, перезапущенный с другой политикой.

// errPolicyHidden — Redis не отдал политику: CONFIG запрещён списком доступа
// или переименован, как у облачных Redis, или ответ незнаком — управляемый
// Redis, прокси. Связь при этом есть, а проверить политику остаётся
// эксплуатанту (site/content/docs/deployment/redis.md).
var errPolicyHidden = errors.New("CONFIG GET отвергнут сервером Redis")

// prepareError — отказ связи на подготовке нового соединения: HELLO или
// CONFIG GET политики. Команда, ради которой соединение открывалось, ещё не
// уходила, и скрипт партии считает отказ определённым (classify, ADR-0059).
// Unwrap у типа нет: go-redis снимает с отказа OnConnect одну обёртку
// (initPooledConn, v9.23.0), и от типа ничего бы не осталось. Причину
// errors.Is и errors.As видят методами Is и As.
type prepareError struct{ cause error }

func (e prepareError) Error() string {
	return "подготовка соединения Redis: " + e.cause.Error()
}

func (e prepareError) Is(target error) bool { return errors.Is(e.cause, target) }

func (e prepareError) As(target any) bool { return errors.As(e.cause, target) }

// serverConn — соединение глазами проверки политики: *goredis.Conn в бою,
// подставное — в тесте без сервера.
type serverConn interface {
	Process(ctx context.Context, cmd goredis.Cmder) error
	ConfigGet(ctx context.Context, parameter string) *goredis.MapStringStringCmd
}

// transientReplies — начала ответов Redis, после которых тот же сервер
// скоро ответит политикой: BUSY (у CONFIG GET нет флага allow-busy, по
// документации Redis), LOADING, MASTERDOWN, TRYAGAIN.
var transientReplies = []string{"BUSY", "LOADING", "MASTERDOWN", "TRYAGAIN"}

// evictionPolicy спрашивает у Redis политику вытеснения. Ответ Redis вместо
// политики — errPolicyHidden с этим ответом, кроме преходящего
// (transientReplies): тот — отказ, без ответа о политике, как и отказ связи.
// Скрытая политика — ответ, который не изменится сам: NOPERM, переименованная
// команда, незнакомый текст управляемого Redis или прокси. Отвергать
// соединение на нём значило бы остановить хранилище целиком (ADR-0081).
func evictionPolicy(ctx context.Context, c serverConn) (string, error) {
	policy, err := c.ConfigGet(ctx, "maxmemory-policy").Result()
	var answer goredis.Error
	switch {
	case errors.As(err, &answer) && !slices.ContainsFunc(transientReplies, func(p string) bool {
		return strings.HasPrefix(err.Error(), p+" ")
	}):
		return "", fmt.Errorf("%w: %w", errPolicyHidden, err)
	case err != nil:
		return "", err
	}
	return policy["maxmemory-policy"], nil
}

// evictsAny отвечает, вытесняет ли политика под давлением памяти любые
// ключи, а не только ключи со сроком: allkeys-lru, allkeys-lfu,
// allkeys-random. Ключей без срока — счётчика mid, потока шины — noeviction и
// volatile-* не трогают.
func evictsAny(policy string) bool { return strings.HasPrefix(policy, "allkeys-") }

// policyCheck — проверка политики вытеснения на новых соединениях одного
// владельца: хранилища или шины (у шины — обоих её клиентов). react — решение
// владельца по ответу Redis (политика или отказ CONFIG GET) или отказу связи;
// fresh — ответ не тот, что в прошлый раз: соединений в пуле десятки, и
// пишет владелец только о новом. Отказ react отвергает соединение.
//
// replica — решение по ответу реплики (роль replica в HELLO); nil — тот же
// react. Клиент Redis Cluster держит соединения и с репликами: через них он
// читает раскладку слотов (ADR-0082). Ответы мастеров и реплик новыми
// считаются порознь: пул кластера открывает те и другие вперемешку.
type policyCheck struct {
	react   func(policy string, err error, fresh bool) error
	replica func(policy string, err error, fresh bool) error

	mu    sync.Mutex
	seen  [2]string // последний ответ мастера и реплики
	known [2]bool
}

// hiddenPolicy — ответ «Redis политику не отдал» в policyCheck.seen.
const hiddenPolicy = "\x00hidden"

// onConnect — OnConnect клиента go-redis.
func (c *policyCheck) onConnect(ctx context.Context, cn *goredis.Conn) error { return c.check(ctx, cn) }

// check спрашивает политику на новом соединении и отдаёт ответ владельцу.
// Соединения Sentinel пропускаются: у клиента failover они идут через тот же
// OnConnect, а данных и CONFIG у Sentinel нет. Отказ владельца, кроме отказа
// политики, — отказ связи на подготовке соединения (prepareError).
func (c *policyCheck) check(ctx context.Context, cn serverConn) error {
	sentinel, replica, err := serverRole(ctx, cn)
	switch {
	case err != nil:
		return prepareError{err}
	case sentinel:
		return nil
	}
	policy, err := evictionPolicy(ctx, cn)
	react := c.react
	if replica && c.replica != nil {
		react = c.replica
	}
	err = react(policy, err, c.fresh(replica, policy, err))
	if err == nil || errors.Is(err, errEvictingPolicy) {
		return err
	}
	return prepareError{err}
}

// fresh запоминает ответ Redis и отвечает, отличается ли он от прошлого
// ответа той же роли — мастера или реплики. Отказ связи — не ответ: он не
// запоминается и новым не бывает.
func (c *policyCheck) fresh(replica bool, policy string, err error) bool {
	switch {
	case errors.Is(err, errPolicyHidden):
		policy = hiddenPolicy
	case err != nil:
		return false
	}
	i := 0
	if replica {
		i = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known[i] && c.seen[i] == policy {
		return false
	}
	c.seen[i], c.known[i] = policy, true
	return true
}

// serverRole отвечает, ведёт ли соединение к Sentinel и к реплике. HELLO без
// аргументов протокола соединения не меняет и называет режим сервера (mode)
// и роль (role: master или replica). Команда — в категориях @fast и
// @connection, не @admin и не @dangerous, и правило ACL
// site/content/docs/deployment/redis.md её пускает (TestACLRuleFromDeploymentServesAllPorts).
// Без аргументов её принимает Redis 6.2 и новее (по документации Redis;
// проверено на 7.4). Отказ HELLO ответом сервера — Sentinel старше 6.2 или
// пользователь с явным -hello — считается узлом с данными: у Sentinel тогда
// CONFIG GET отвечает «unknown command», и о политике остаётся запись
// «не проверена»; у реплики — мастером.
func serverRole(ctx context.Context, cn serverConn) (sentinel, replica bool, err error) {
	hello := goredis.NewMapStringInterfaceCmd(ctx, "hello")
	err = cn.Process(ctx, hello)
	var answer goredis.Error
	switch {
	case errors.As(err, &answer):
		return false, false, nil
	case err != nil:
		return false, false, err
	}
	return hello.Val()["mode"] == "sentinel", hello.Val()["role"] == "replica", nil
}
