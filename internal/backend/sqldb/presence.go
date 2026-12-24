package sqldb

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

const (
	privateMark = "p"
	publicMark  = "s"
)

type PresenceOptions struct {
	DSN string

	OnlineTTL   time.Duration
	OnlineDelta time.Duration

	OpTimeout    time.Duration
	MaxOpenConns int

	ReadOnly bool

	Now func() time.Time

	Logger *slog.Logger
}

type Presence struct {
	db *DB
	d  *dialect

	ttl time.Duration
	now func() time.Time
	log *slog.Logger

	// mu охраняет sweptAt.
	mu      sync.Mutex
	sweptAt time.Time

	gate gate

	processPause func(dead []string)
}

func NewPresence(ctx context.Context, o PresenceOptions) (*Presence, error) {
	db, err := openPool(
		ctx,
		Dialect(o.DSN),
		o.DSN,
		Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns, ReadOnly: o.ReadOnly},
	)
	if err != nil {
		return nil, err
	}

	p := &Presence{
		db:  db,
		d:   db.d,
		ttl: o.OnlineTTL + o.OnlineDelta,
		now: o.Now,
		log: o.Logger,
	}
	if o.OnlineTTL <= 0 {
		p.ttl = defaultOnlineTTL + o.OnlineDelta
	}
	if o.OnlineDelta <= 0 {
		p.ttl += defaultOnlineDelta
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	p.gate.prepare = prepareDB(db, componentPresence, db.d.presenceSteps, p.log)
	if err := p.gate.start(ctx, "присутствие", p.log); err != nil {
		_ = db.Close()
		return nil, err
	}
	return p, nil
}

func (p *Presence) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := p.db.op(ctx)
	if err := p.gate.pass(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}

func (p *Presence) Close() error { return p.db.Close() }

func (p *Presence) Ping(ctx context.Context) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return p.db.PingContext(ctx)
}
