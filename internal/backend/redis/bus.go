package redis

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

const (
	// Рост паузы снижает шторм подключений к восстановившемуся Redis.
	defaultReconnectDelay    = 500 * time.Millisecond
	defaultReconnectMaxDelay = 30 * time.Second

	defaultReadIdle = 30 * time.Second

	defaultRetention = 5 * time.Minute

	defaultReplayEnvelopes = 10000
	defaultReplayBytes     = 64 << 20

	readCount = 100

	streamBuffer = 256
)

type BusOptions struct {
	DSN string

	Origin string

	KeyPrefix string

	// MaxOpenConns не включает отдельное соединение чтения.
	OpTimeout    time.Duration
	MaxOpenConns int

	ReconnectDelay    time.Duration
	ReconnectMaxDelay time.Duration

	ReadIdle time.Duration

	Retention time.Duration

	ReplayEnvelopes int
	ReplayBytes     int

	// OnDisconnect вызывается из горутины чтения перед паузой.
	OnDisconnect func(attempt int, delay time.Duration, err error)

	Logger *slog.Logger
}

type Bus struct {
	client goredis.UniversalClient
	dsn    string
	pool   pool
	stream string
	origin string

	retention time.Duration
	replay    replayLimit
	delay     time.Duration
	maxDelay  time.Duration
	readIdle  time.Duration

	last atomic.Int64

	anchors atomic.Uint64

	policy policyCheck

	onDisconnect func(attempt int, delay time.Duration, err error)
	log          *slog.Logger
}

func NewBus(o BusOptions) (*Bus, error) {
	pl := newPool(o.OpTimeout, o.MaxOpenConns)
	b := &Bus{
		dsn:          o.DSN,
		pool:         pl,
		stream:       busStream(prefixOr(o.KeyPrefix)),
		origin:       o.Origin,
		retention:    o.Retention,
		replay:       replayLimit{o.ReplayEnvelopes, o.ReplayBytes},
		delay:        o.ReconnectDelay,
		maxDelay:     o.ReconnectMaxDelay,
		readIdle:     o.ReadIdle,
		onDisconnect: o.OnDisconnect,
		log:          o.Logger,
	}
	if b.delay <= 0 {
		b.delay = defaultReconnectDelay
	}
	if b.maxDelay < b.delay {
		b.maxDelay = max(defaultReconnectMaxDelay, b.delay)
	}
	if b.readIdle <= 0 {
		b.readIdle = defaultReadIdle
	}
	if b.retention <= 0 {
		b.retention = defaultRetention
	}
	if b.replay.envelopes <= 0 {
		b.replay.envelopes = defaultReplayEnvelopes
	}
	if b.replay.bytes <= 0 {
		b.replay.bytes = defaultReplayBytes
	}
	if b.log == nil {
		b.log = slog.Default()
	}
	b.policy.react = b.notePolicy
	client, err := newClient(o.DSN, pl, &b.policy)
	if err != nil {
		return nil, err
	}
	b.client = client
	return b, nil
}

// Хеш-тег {bus} закрепляет слот Redis Cluster.
func busStream(prefix string) string { return prefix + ":{bus}" }

// Клиент чтения закрывается отменой контекста Subscribe, не Close.
func (b *Bus) Close() error { return b.client.Close() }

func (b *Bus) Ping(ctx context.Context) error {
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	return b.client.Ping(ctx).Err()
}

func (b *Bus) Publish(ctx context.Context, envs ...push.Envelope) error {
	raws := make([][]byte, 0, len(envs))
	for _, env := range envs {
		raw, err := encodeEnvelope(env)
		if err != nil {
			return fmt.Errorf("%w: %w", push.ErrUnsendable, err)
		}
		raws = append(raws, raw)
	}
	if len(raws) == 0 {
		return nil
	}
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	below := trimBelow(b.last.Load(), b.retention)
	cmds, err := b.client.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for _, raw := range raws {
			p.XAdd(ctx, b.entry(below, map[string]any{fieldEnvelope: raw}))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("публикация %d конвертов на шину: %w", len(raws), err)
	}
	if last, ok := cmds[len(cmds)-1].(*goredis.StringCmd); ok {
		b.advance(last.Val())
	}
	return nil
}

// Синхронный якорь не даёт первой публикации обогнать подписку.
func (b *Bus) Subscribe(ctx context.Context) (<-chan push.Envelope, error) {
	reader, err := b.newReader()
	if err != nil {
		return nil, err
	}
	src := &tail{b: b, c: reader}
	stream := make(chan push.Envelope, streamBuffer)
	pos, err := src.anchor(ctx)
	if err != nil {
		b.log.Error("подписка на шину не установлена", slog.Any("error", err))
	}
	go func() {
		// Блокирующее чтение go-redis не слышит отмену без закрытия клиента.
		stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
		defer func() {
			if stop() {
				_ = reader.Close()
			}
		}()
		b.run(ctx, src, pos, err, stream)
	}()
	return stream, nil
}

func (b *Bus) newReader() (goredis.UniversalClient, error) {
	return newClient(b.dsn, newPool(b.pool.opTimeout, 1), &b.policy)
}
