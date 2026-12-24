package sqldb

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

type StoreOptions struct {
	// Явный Driver не заменяется диалектом DSN: несовпадение — ошибка.
	Driver string
	DSN    string

	MessageTTL time.Duration
	ChannelTTL time.Duration

	OpTimeout    time.Duration
	MaxOpenConns int

	ReadOnly bool

	Now func() time.Time

	Logger *slog.Logger
}

type Store struct {
	db *DB
	d  *dialect

	messageTTL time.Duration
	channelTTL time.Duration

	messageTTLSeconds uint32

	now func() time.Time
	// Без подмены Now mid использует часы СУБД; expiry — часы процесса.
	midSecond func() sql.NullInt64

	log  *slog.Logger
	gate gate

	gcHold func(stage, channel string)

	gcPause func(channels []string)

	commitFault func(stage string) error
}

func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	db, err := openPool(
		ctx,
		o.Driver,
		o.DSN,
		Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns, ReadOnly: o.ReadOnly},
	)
	if err != nil {
		return nil, err
	}
	if len(db.d.storeSteps) == 0 {
		_ = db.Close()
		return nil, fmt.Errorf(
			"sqldb: историю сообщений на диалекте %s ведёт отдельный драйвер store.driver = %q", db.d.name, db.d.name)
	}

	s := &Store{
		db:         db,
		d:          db.d,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() sql.NullInt64 { return sql.NullInt64{} },
		log:        o.Logger,
	}
	if o.Now != nil {
		s.midSecond = func() sql.NullInt64 { return sql.NullInt64{Int64: o.Now().Unix(), Valid: true} }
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
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	s.gate.prepare = prepareDB(db, componentStore, db.d.storeSteps, s.log)
	if err := s.gate.start(ctx, "хранилище", s.log); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return s.db.PingContext(ctx)
}

func (s *Store) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := s.db.op(ctx)
	if err := s.gate.pass(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}
