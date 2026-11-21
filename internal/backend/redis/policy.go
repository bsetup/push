package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	goredis "github.com/redis/go-redis/v9"
)

// Политика вытеснения Redis (maxmemory-policy): вопрос и разбор ответа общие
// у хранилища и шины, а решение у каждого своё. Хранилищу allkeys-* — отказ:
// вытесненный счётчик mid ломает порядок молча (store_check.go). Шине —
// предупреждение: вытесненный поток ловит проверка непрерывности
// (bus_policy.go, ADR-0080).

// errPolicyHidden — Redis не отдал политику: CONFIG запрещён списком доступа
// или переименован, как у облачных Redis. Связь при этом есть, а проверить
// политику остаётся эксплуатанту (docs/deployment.md §2.4).
var errPolicyHidden = errors.New("CONFIG GET отвергнут сервером Redis")

// evictionPolicy спрашивает у Redis политику вытеснения. Отказ самого Redis —
// errPolicyHidden с его ответом, иной отказ — отказ связи.
func evictionPolicy(ctx context.Context, c *goredis.Client) (string, error) {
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
