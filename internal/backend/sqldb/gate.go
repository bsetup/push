package sqldb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/backend/sqlite"
)

// Подготовка в другой операции не ожидается.
var errPreparing = errors.New("связь с СУБД устанавливается")

// refusal — отказ, который не исчезнет сам: работать с этой базой нельзя.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func isRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

type gate struct {
	mu      sync.Mutex
	ready   atomic.Bool
	refused error
	prepare func(ctx context.Context) error
}

func (g *gate) pass(ctx context.Context) error {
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
	err := g.prepare(ctx)
	switch {
	case err == nil:
		g.ready.Store(true)
	case isRefusal(err):
		g.refused = err
	}
	return err
}

func (g *gate) start(ctx context.Context, port string, log *slog.Logger) error {
	err := g.pass(ctx)
	if err == nil || isRefusal(err) {
		return err
	}
	log.Error(port+" недоступно при старте: процесс запускается, работы старта (проверка связи, миграция схемы) "+
		"пройдут при первой удачной связи", slog.String("port", port), slog.Any("error", err))
	return nil
}

func prepareDB(db *DB, component string, steps [][]string, log *slog.Logger) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		pingCtx, cancel := db.op(ctx)
		err := db.PingContext(pingCtx)
		cancel()
		if err != nil {
			err = fmt.Errorf("sqldb: база недоступна (%s): %w", db.d.name, err)
			if db.d.name == DriverSQLite {
				return &refusal{err}
			}
			return err
		}
		if db.pool.ReadOnly {
			if err = checkVersion(ctx, db, component, steps); err != nil {
				return &refusal{err}
			}
			return nil
		}
		err = migrate(ctx, db, component, steps, log)
		if err != nil && (db.d.name == DriverSQLite || db.d.denied(err) || errors.Is(err, sqlite.ErrSchemaNewer)) {
			return &refusal{err}
		}
		return err
	}
}
