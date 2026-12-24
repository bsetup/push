package redis

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	maxPerKey = 100
	maxTotal  = 200

	// defaultStoreTTL применяется, когда горизонт не задан (ноль).
	defaultStoreTTL = 24 * time.Hour

	// serverClock просит скрипт взять секунду у Redis.
	serverClock = -1
)

type StoreOptions struct {
	DSN       string
	KeyPrefix string

	MessageTTL time.Duration
	ChannelTTL time.Duration

	// Ноль означает умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// Now подменяет часы хранилища для тестов.
	Now func() time.Time

	Logger *slog.Logger
}

// Store проверяет срок по часам драйвера; TTL Redis подчищает ключи,
// оставленные сборщиком мусора (ADR-0025).
type Store struct {
	client goredis.UniversalClient
	pool   pool
	prefix string

	messageTTL time.Duration
	channelTTL time.Duration

	messageTTLSeconds uint32

	now func() time.Time
	// midSecond использует общие часы Redis для порядка mid;
	// протухание считается по локальным часам now.
	midSecond func() int64

	log *slog.Logger

	policy  policyCheck
	refused atomic.Pointer[error]

	// commit подменяется тестом скриптом с обрывом посередине.
	commit *goredis.Script

	// gcPause — тестовый шов между выборкой и удалением индексов.
	gcPause func(keys []string)

	writtenMu sync.Mutex
	written   map[string]time.Time
}

func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	p := newPool(o.OpTimeout, o.MaxOpenConns)
	s := &Store{
		pool:       p,
		prefix:     prefixOr(o.KeyPrefix),
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() int64 { return serverClock },
		log:        o.Logger,
		commit:     newCommitScript(),
		written:    map[string]time.Time{},
	}
	if o.Now != nil {
		s.midSecond = func() int64 { return o.Now().Unix() }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultStoreTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultStoreTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	s.policy.react, s.policy.replica = s.notePolicy, s.noteReplicaPolicy
	client, err := newClient(o.DSN, p, &s.policy)
	if err != nil {
		return nil, err
	}
	s.client = client
	if err := s.start(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.client.Close() }

func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return s.client.Ping(ctx).Err()
}
