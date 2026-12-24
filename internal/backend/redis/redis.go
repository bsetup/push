package redis

import (
	"context"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/config"
)

const defaultKeyPrefix = "bspush"

const (
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// defaultReadTimeout соответствует умолчанию go-redis v9.24.1.
	defaultReadTimeout = 5 * time.Second
)

type pool struct {
	opTimeout    time.Duration
	maxOpenConns int
}

func newPool(opTimeout time.Duration, maxOpenConns int) pool {
	if opTimeout <= 0 {
		opTimeout = defaultOpTimeout
	}
	if maxOpenConns <= 0 {
		maxOpenConns = defaultMaxOpenConns
	}
	return pool{opTimeout: opTimeout, maxOpenConns: maxOpenConns}
}

func (p pool) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, p.opTimeout)
}

func newClient(dsn string, p pool, check *policyCheck) (goredis.UniversalClient, error) {
	useProcessLog()
	addr, err := config.ParseRedisAddress(dsn)
	if err != nil {
		return nil, err
	}
	if opt := addr.Cluster; opt != nil {
		p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
		if check != nil {
			opt.OnConnect = check.onConnect
		}
		return goredis.NewClusterClient(opt), nil
	}
	if opt := addr.Failover; opt != nil {
		p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
		if check != nil {
			opt.OnConnect = check.onConnect
		}
		return goredis.NewFailoverClient(opt), nil
	}
	opt := addr.Node
	p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
	if check != nil {
		opt.OnConnect = check.onConnect
	}
	return goredis.NewClient(opt), nil
}

// tune ограничивает общий пул, включая конвейеры: PoolSize сам
// по себе не предел. ContextTimeoutEnabled переносит срок на сокет.
// Без заданного read_timeout срок чтения не короче op_timeout:
// ранний обрыв ответа скрипта делает исход партии неизвестным
// (ADR-0059).
func (p pool) tune(size, active, pipeline *int, read *time.Duration, contextTimeout *bool) {
	*size, *active, *pipeline = p.maxOpenConns, p.maxOpenConns, -1
	if *read == 0 {
		*read = max(defaultReadTimeout, p.opTimeout)
	}
	*contextTimeout = true
}

func prefixOr(prefix string) string {
	if prefix == "" {
		return defaultKeyPrefix
	}
	return prefix
}
