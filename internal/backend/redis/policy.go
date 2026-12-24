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

var errPolicyHidden = errors.New("CONFIG GET отвергнут сервером Redis")

// prepareError означает, что команда ещё не отправлена (ADR-0059).
// У него нет Unwrap: go-redis снимает одну обёртку OnConnect;
// Is и As сохраняют доступ к причине.
type prepareError struct{ cause error }

func (e prepareError) Error() string {
	return "подготовка соединения Redis: " + e.cause.Error()
}

func (e prepareError) Is(target error) bool { return errors.Is(e.cause, target) }

func (e prepareError) As(target any) bool { return errors.As(e.cause, target) }

type serverConn interface {
	Process(ctx context.Context, cmd goredis.Cmder) error
	ConfigGet(ctx context.Context, parameter string) *goredis.MapStringStringCmd
}

var transientReplies = []string{"BUSY", "LOADING", "MASTERDOWN", "TRYAGAIN"}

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

func evictsAny(policy string) bool { return strings.HasPrefix(policy, "allkeys-") }

type policyCheck struct {
	react   func(policy string, err error, fresh bool) error
	replica func(policy string, err error, fresh bool) error

	mu    sync.Mutex
	seen  [2]string
	known [2]bool
}

const hiddenPolicy = "\x00hidden"

func (c *policyCheck) onConnect(ctx context.Context, cn *goredis.Conn) error { return c.check(ctx, cn) }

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

// serverRole считает серверный отказ HELLO неизвестной ролью:
// старый Sentinel может не поддерживать команду.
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
