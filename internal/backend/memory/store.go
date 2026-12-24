// Package memory содержит драйверы в памяти. Store предназначен для тестов:
// карты не возвращают пиковую память, а сборщик обходит всю историю
// под замком, задерживая публикации и докачку.
package memory

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

const (
	maxPerKey = 100
	maxTotal  = 200

	defaultTTL = 24 * time.Hour
)

type StoreOptions struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

type Store struct {
	now        func() time.Time
	messageTTL time.Duration
	channelTTL time.Duration

	messageTTLSeconds uint32
	log               *slog.Logger

	mu      sync.Mutex
	tenants map[string]*tenantData
}

type tenantData struct {
	lastSec int64
	counter uint64
	msgs    map[protocol.MessageID]stored
	index   map[indexKey][]protocol.MessageID
}

type indexKey struct {
	public bool
	id     channel.ID
}

// stored изолирует историю от последующих изменений сообщения.
type stored struct {
	body      []byte
	expiresAt time.Time
}

func NewStore(o StoreOptions) *Store {
	s := &Store{
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
		tenants:    map[string]*tenantData{},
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
	return s
}

func (s *Store) Close() error { return nil }

func (s *Store) Ping(context.Context) error { return nil }

// tenantLocked вызывается только под mu.
func (s *Store) tenantLocked(tenant string) *tenantData {
	td := s.tenants[tenant]
	if td == nil {
		td = &tenantData{
			msgs:  map[protocol.MessageID]stored{},
			index: map[indexKey][]protocol.MessageID{},
		}
		s.tenants[tenant] = td
	}
	return td
}
