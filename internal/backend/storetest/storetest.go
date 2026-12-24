package storetest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type Store interface {
	push.Store
	CollectGarbage(ctx context.Context) (int, error)
}

type Options struct {
	Now        func() time.Time
	MessageTTL time.Duration
	ChannelTTL time.Duration
}

// Factory возвращает пустое хранилище и регистрирует t.Cleanup.
type Factory func(t *testing.T, o Options) Store

var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

const (
	chanA     = "aa000000000000000000000000000001"
	chanB     = "bb000000000000000000000000000002"
	chanPub   = "cc000000000000000000000000000003"
	tenantA   = "portal-a"
	tenantB   = "portal-b"
	shortTTL  = time.Hour
	fullDay   = 24 * time.Hour
	dayExpiry = uint32(86400)
)

func Run(t *testing.T, newStore Factory) {
	t.Helper()

	t.Run("Commit выдаёт партии mid подряд", func(t *testing.T) { testCommitIssuesConsecutiveIDs(t, newStore) })
	t.Run("Commit считает счётчик отдельно по арендаторам", func(t *testing.T) { testCommitCountsPerTenant(t, newStore) })
	t.Run("Commit переживает перевод часов назад и очистку", func(t *testing.T) { testCommitResilient(t, newStore) })
	t.Run(
		"Commit после очистки в ту же секунду не даёт меньшего mid",
		func(t *testing.T) { testCommitAfterWipeInSameSecond(t, newStore) },
	)
	t.Run("Commit атомарен под конкурентной нагрузкой", func(t *testing.T) { testCommitConcurrent(t, newStore) })
	t.Run("Commit виден читателю только целиком", func(t *testing.T) { testCommitIsVisibleAsWhole(t, newStore) })
	t.Run(
		"Commit с отказом посреди партии не оставляет ни mid, ни строки",
		func(t *testing.T) { testCommitFailureLeavesNothing(t, newStore) },
	)
	t.Run("Commit партии 100 сообщений по 100 получателям", func(t *testing.T) { testCommitLargePartition(t, newStore) })
	t.Run("Commit не хранит эфемерное сообщение", func(t *testing.T) { testCommitEphemeral(t, newStore) })
	t.Run("Commit ограничивает expiry потолком message_ttl", func(t *testing.T) { testCommitClampsExpiry(t, newStore) })
	t.Run("Commit без получателей ничего не пишет", func(t *testing.T) { testCommitWithoutReceivers(t, newStore) })

	t.Run("Since отдаёт накопленное строго после курсора", func(t *testing.T) { testSinceAfterCursor(t, newStore) })
	t.Run("Since отсекает историю по 100 на ключ и 200 суммарно", func(t *testing.T) { testSinceLimits(t, newStore) })
	t.Run("Since различает приватное и публичное пространства", func(t *testing.T) { testSinceNamespaces(t, newStore) })
	t.Run(
		"Since не дедуплицирует сообщение по нескольким ключам",
		func(t *testing.T) { testSinceKeepsDuplicatesAcrossKeys(t, newStore) },
	)
	t.Run("Since не видит записи чужого арендатора", func(t *testing.T) { testTenantIsolation(t, newStore) })
	t.Run("LastID отдаёт максимум по всем ключам", func(t *testing.T) { testLastID(t, newStore) })

	t.Run("GC чистит протухшее, не трогая активный канал", func(t *testing.T) { testCollectGarbage(t, newStore) })
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func newClock() *clock { return &clock{at: base} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

func (c *clock) Advance(d time.Duration) { c.Set(c.Now().Add(d)) }

func (c *clock) options() Options {
	return Options{Now: c.Now, MessageTTL: fullDay, ChannelTTL: fullDay}
}

func put(t *testing.T, st Store, tenant, body string, expiry uint32, rcpt ...channel.Ref) protocol.MessageID {
	t.Helper()
	return commit(t, st, tenant, draft(body, expiry, rcpt...))[0]
}

func bodies(msgs []*pb.OutgoingMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.GetBody())
	}
	return out
}

func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

func digits(ids []protocol.MessageID) string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return strings.Join(out, ", ")
}
