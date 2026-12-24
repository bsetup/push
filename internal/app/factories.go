package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/backend/redis"
	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
)

type (
	store interface {
		push.Store
		CollectGarbage(ctx context.Context) (int, error)
		pinger
		io.Closer
	}

	bus interface {
		push.Bus
		pinger
		io.Closer
	}

	presence interface {
		push.Presence
		pinger
		io.Closer
	}
)

type driverDeps struct {
	Limits config.Limits

	Origin string

	BusRetention time.Duration

	Metrics *stats.Metrics

	Logger *slog.Logger

	ReadOnly bool
}

type factory[T any] func(ctx context.Context, cfg config.Driver, deps driverDeps) (T, error)

var (
	storeFactories = map[string]factory[store]{
		config.DriverMemory: func(_ context.Context, _ config.Driver, deps driverDeps) (store, error) {
			return memory.NewStore(memory.StoreOptions{
				MessageTTL: deps.Limits.MessageTTL.Duration(),
				ChannelTTL: deps.Limits.ChannelTTL.Duration(),
				Logger:     deps.Logger,
			}), nil
		},
		config.DriverSQLite: func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
			return sqlite.NewStore(ctx, cfg.DSN, sqlite.Options{
				MessageTTL:   deps.Limits.MessageTTL.Duration(),
				ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
		config.DriverRedis: func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
			return redis.NewStore(ctx, redis.StoreOptions{
				DSN:          cfg.DSN,
				MessageTTL:   deps.Limits.MessageTTL.Duration(),
				ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				Logger:       deps.Logger,
			})
		},
		config.DriverMySQL:    sqlStore(config.DriverMySQL),
		config.DriverPostgres: sqlStore(config.DriverPostgres),
	}

	busFactories = map[string]factory[bus]{
		config.DriverLocal: func(_ context.Context, _ config.Driver, _ driverDeps) (bus, error) {
			return memory.NewBus(), nil
		},
		config.DriverRedis: redisBus(redis.NewBus),
	}

	presenceFactories = map[string]factory[presence]{
		config.DriverMemory: func(_ context.Context, _ config.Driver, deps driverDeps) (presence, error) {
			return memory.NewPresence(memory.PresenceOptions{
				OnlineTTL:   deps.Limits.OnlineTTL.Duration(),
				OnlineDelta: deps.Limits.OnlineDelta.Duration(),
				Logger:      deps.Logger,
			}), nil
		},
		config.DriverRedis: func(_ context.Context, cfg config.Driver, deps driverDeps) (presence, error) {
			return redis.NewPresence(redis.PresenceOptions{
				DSN:          cfg.DSN,
				OnlineTTL:    deps.Limits.OnlineTTL.Duration(),
				OnlineDelta:  deps.Limits.OnlineDelta.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
		config.DriverSQL: func(ctx context.Context, cfg config.Driver, deps driverDeps) (presence, error) {
			return sqldb.NewPresence(ctx, sqldb.PresenceOptions{
				DSN:          cfg.DSN,
				OnlineTTL:    deps.Limits.OnlineTTL.Duration(),
				OnlineDelta:  deps.Limits.OnlineDelta.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
	}
)

func redisBus(newBus func(redis.BusOptions) (*redis.Bus, error)) factory[bus] {
	return func(_ context.Context, cfg config.Driver, deps driverDeps) (bus, error) {
		return newBus(redis.BusOptions{
			DSN:          cfg.DSN,
			Origin:       deps.Origin,
			OpTimeout:    cfg.OpTimeout.Duration(),
			MaxOpenConns: cfg.MaxOpenConns,
			Retention:    deps.BusRetention,
			OnDisconnect: func(int, time.Duration, error) { deps.Metrics.BusDisconnected() },
			Logger:       deps.Logger,
		})
	}
}

func sqlStore(driver string) factory[store] {
	return func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
		return sqldb.NewStore(ctx, sqldb.StoreOptions{
			Driver:       driver,
			DSN:          cfg.DSN,
			MessageTTL:   deps.Limits.MessageTTL.Duration(),
			ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
			OpTimeout:    cfg.OpTimeout.Duration(),
			MaxOpenConns: cfg.MaxOpenConns,
			ReadOnly:     deps.ReadOnly,
			Logger:       deps.Logger,
		})
	}
}

func buildDrivers(
	ctx context.Context,
	cfg config.Config,
	deps driverDeps,
	shelf *shelf,
) (store, bus, presence, error) {
	st, err := build(ctx, "store", storeFactories, cfg.Store, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("store", st.Close)

	deps.BusRetention = cfg.Bus.Retention.Duration()
	bs, err := build(ctx, "bus", busFactories, cfg.Bus.Driver, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("bus", bs.Close)

	pr, err := build(ctx, "presence", presenceFactories, cfg.Presence, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("presence", pr.Close)
	return st, bs, pr, nil
}

func build[T any](
	ctx context.Context,
	port string,
	table map[string]factory[T],
	cfg config.Driver,
	deps driverDeps,
) (T, error) {
	var zero T
	f, ok := table[cfg.Name]
	if !ok {
		return zero, fmt.Errorf("драйвер %s = %q ещё не реализован", port, cfg.Name)
	}
	drv, err := f(ctx, cfg, deps)
	if err != nil {
		return zero, fmt.Errorf("драйвер %s = %q: %w", port, cfg.Name, err)
	}
	return drv, nil
}
