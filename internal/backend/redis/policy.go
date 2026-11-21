package redis

import (
	"context"
	"errors"
	"fmt"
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
// или переименован, как у облачных Redis. Связь при этом есть, а проверить
// политику остаётся эксплуатанту (docs/deployment.md §2.4).
var errPolicyHidden = errors.New("CONFIG GET отвергнут сервером Redis")

// serverConn — соединение глазами проверки политики: *goredis.Conn в бою,
// подставное — в тесте без сервера.
type serverConn interface {
	Process(ctx context.Context, cmd goredis.Cmder) error
	ConfigGet(ctx context.Context, parameter string) *goredis.MapStringStringCmd
}

// evictionPolicy спрашивает у Redis политику вытеснения. Отказ самого Redis —
// errPolicyHidden с его ответом, иной отказ — отказ связи.
func evictionPolicy(ctx context.Context, c serverConn) (string, error) {
	policy, err := c.ConfigGet(ctx, "maxmemory-policy").Result()
	var answer goredis.Error
	switch {
	case errors.As(err, &answer):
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
type policyCheck struct {
	react func(policy string, err error, fresh bool) error

	mu    sync.Mutex
	seen  string
	known bool
}

// hiddenPolicy — ответ «Redis политику не отдал» в policyCheck.seen.
const hiddenPolicy = "\x00hidden"

// onConnect — OnConnect клиента go-redis.
func (c *policyCheck) onConnect(ctx context.Context, cn *goredis.Conn) error { return c.check(ctx, cn) }

// check спрашивает политику на новом соединении и отдаёт ответ владельцу.
// Соединения Sentinel пропускаются: у клиента failover они идут через тот же
// OnConnect, а данных и CONFIG у Sentinel нет.
func (c *policyCheck) check(ctx context.Context, cn serverConn) error {
	sentinel, err := isSentinel(ctx, cn)
	if err != nil || sentinel {
		return err
	}
	policy, err := evictionPolicy(ctx, cn)
	return c.react(policy, err, c.fresh(policy, err))
}

// fresh запоминает ответ Redis и отвечает, отличается ли он от прошлого.
// Отказ связи — не ответ: он не запоминается и новым не бывает.
func (c *policyCheck) fresh(policy string, err error) bool {
	switch {
	case errors.Is(err, errPolicyHidden):
		policy = hiddenPolicy
	case err != nil:
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known && c.seen == policy {
		return false
	}
	c.seen, c.known = policy, true
	return true
}

// isSentinel отвечает, ведёт ли соединение к Sentinel. HELLO без аргументов
// протокола соединения не меняет, называет режим сервера (mode) и разрешён
// любому пользователю. Без аргументов его принимает Redis 6.2 и новее (по
// документации Redis; проверено на 7.4). Отказ HELLO ответом сервера
// считается узлом с данными: Sentinel старше 6.2 драйвер не поддерживает.
func isSentinel(ctx context.Context, cn serverConn) (bool, error) {
	hello := goredis.NewMapStringInterfaceCmd(ctx, "hello")
	err := cn.Process(ctx, hello)
	var answer goredis.Error
	switch {
	case errors.As(err, &answer):
		return false, nil
	case err != nil:
		return false, err
	}
	return hello.Val()["mode"] == "sentinel", nil
}
