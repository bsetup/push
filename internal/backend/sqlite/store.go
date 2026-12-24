package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

const (
	maxPerKey = 100
	maxTotal  = 200

	defaultTTL = 24 * time.Hour
)

type Options struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration

	OpTimeout    time.Duration
	MaxOpenConns int

	ReadOnly bool

	Now    func() time.Time
	Logger *slog.Logger
}

type Store struct {
	db   *sql.DB
	pool Pool
	// Очередь предотвращает голодание писателей из-за busy handler SQLite.
	writer            chan struct{}
	now               func() time.Time
	messageTTL        time.Duration
	channelTTL        time.Duration
	messageTTLSeconds uint32
	log               *slog.Logger

	gcPortion int
	gcPause   func()
}

func NewStore(ctx context.Context, dsn string, o Options) (*Store, error) {
	check, dsn, err := integrityMode(dsn)
	if err != nil {
		return nil, err
	}
	pool := Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns}
	var db *sql.DB
	if o.ReadOnly {
		if db, err = OpenReadOnly(ctx, dsn, pool); err != nil {
			return nil, err
		}
		err = CheckVersion(ctx, db, componentStore, storeSteps)
	} else {
		if db, err = Open(ctx, dsn, pool); err != nil {
			return nil, err
		}
		err = prepare(ctx, db, dsn, check, o.Logger)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &Store{
		db:         db,
		writer:     make(chan struct{}, 1),
		pool:       pool.withDefaults(),
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.gcPortion = defaultGCPortion
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	return s.db.PingContext(ctx)
}

func (s *Store) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.pool.OpTimeout)
}

// Возвращённая функция освобождает очередь записи.
func (s *Store) write(ctx context.Context) (func(), error) {
	select {
	case s.writer <- struct{}{}:
		return func() { <-s.writer }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("очередь записи в файл базы: %w", ctx.Err())
	}
}
