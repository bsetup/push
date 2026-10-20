// Package storetest — контрактный набор тестов порта Store, единый для всех
// драйверов (NFR-10). Драйвер объявляет у себя один тест, вызывающий Run со
// своей фабрикой, и добавляет рядом только то, что специфично именно для него.
//
// Пакет не может называться storetest_test: его импортируют тесты других
// пакетов, а _test-пакеты за свои пределы не экспортируются — тот же приём,
// что у net/http/httptest.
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

// Store — порт Store целиком, как его видит процесс: консьюмерский интерфейс
// ядра плюс сборщик мусора. GC вызывает не push, а фоновый цикл, поэтому в
// push.Store его нет — но обязателен он для любого драйвера (ADR-0008).
type Store interface {
	push.Store
	Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error)
	CollectGarbage(ctx context.Context) (int, error)
}

// Options — то, чем контракт управляет в драйвере: часы хранилища и два
// горизонта. Часы обязаны быть подменяемыми — иначе не проверить ни
// протухание, ни защиту от перевода часов назад (FR-32).
type Options struct {
	Now        func() time.Time
	MessageTTL time.Duration
	ChannelTTL time.Duration
}

// Factory открывает пустое хранилище на заданных настройках и сама
// регистрирует освобождение ресурсов через t.Cleanup. Повторный вызов внутри
// одного теста обязан дать именно пустое хранилище: на этом держится проверка
// FR-32, где хранилище пересоздают с нуля.
type Factory func(t *testing.T, o Options) Store

// base — точка отсчёта управляемых часов: фиксированное время вместо
// time.Now, чтобы горизонты и протухание считались от известной секунды.
var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

const (
	// Идентификаторы каналов контракта. Настоящие порождаются как md5;
	// контракту важна только различимость, поэтому они читаемые.
	chanA     = "aa000000000000000000000000000001"
	chanB     = "bb000000000000000000000000000002"
	chanPub   = "cc000000000000000000000000000003"
	tenantA   = "portal-a"
	tenantB   = "portal-b"
	shortTTL  = time.Hour
	fullDay   = 24 * time.Hour
	dayExpiry = uint32(86400)
)

// Run прогоняет контракт порта Store поверх фабрики драйвера (NFR-10).
func Run(t *testing.T, newStore Factory) {
	t.Helper()

	t.Run("NextID выдаёт монотонные идентификаторы", func(t *testing.T) { testNextIDMonotonic(t, newStore) })
	t.Run("NextID считает счётчик отдельно по арендаторам", func(t *testing.T) { testNextIDPerTenant(t, newStore) })
	t.Run("NextID переживает очистку хранилища и перевод часов", func(t *testing.T) { testNextIDResilient(t, newStore) })
	t.Run("NextID атомарен под конкурентной нагрузкой", func(t *testing.T) { testNextIDConcurrent(t, newStore) })

	t.Run("Commit выдаёт партии mid подряд", func(t *testing.T) { testCommitIssuesConsecutiveIDs(t, newStore) })
	t.Run("Commit считает счётчик отдельно по арендаторам", func(t *testing.T) { testCommitCountsPerTenant(t, newStore) })
	t.Run("Commit виден читателю только целиком", func(t *testing.T) { testCommitIsVisibleAsWhole(t, newStore) })
	t.Run("Commit после очистки в ту же секунду не даёт меньшего mid", func(t *testing.T) { testCommitAfterWipeInSameSecond(t, newStore) })
	t.Run("Commit с отказом посреди партии не оставляет ни mid, ни строки", func(t *testing.T) { testCommitFailureLeavesNothing(t, newStore) })
	t.Run("Commit партии 100 сообщений по 100 получателям", func(t *testing.T) { testCommitLargePartition(t, newStore) })

	t.Run("Since отдаёт накопленное строго после курсора", func(t *testing.T) { testSinceAfterCursor(t, newStore) })
	t.Run("Since отсекает историю по 100 на ключ и 200 суммарно", func(t *testing.T) { testSinceLimits(t, newStore) })
	t.Run("Since различает приватное и публичное пространства", func(t *testing.T) { testSinceNamespaces(t, newStore) })
	t.Run("Since не дедуплицирует сообщение по нескольким ключам", func(t *testing.T) { testSinceKeepsDuplicatesAcrossKeys(t, newStore) })
	t.Run("Since не видит записи чужого арендатора", func(t *testing.T) { testTenantIsolation(t, newStore) })
	t.Run("Append не хранит эфемерное сообщение", func(t *testing.T) { testAppendEphemeral(t, newStore) })
	t.Run("Append ограничивает expiry потолком message_ttl", func(t *testing.T) { testAppendClampsExpiry(t, newStore) })
	t.Run("Append дважды одно сообщение не удваивает выдачу", func(t *testing.T) { testAppendIdempotent(t, newStore) })
	t.Run("Append без получателей ничего не пишет", func(t *testing.T) { testAppendWithoutReceivers(t, newStore) })
	t.Run("LastID отдаёт максимум по всем ключам", func(t *testing.T) { testLastID(t, newStore) })

	t.Run("GC чистит протухшее, не трогая активный канал", func(t *testing.T) { testCollectGarbage(t, newStore) })
}

// clock — управляемые часы хранилища. Контракту нужно двигать время и вперёд
// (протухание, горизонты GC), и назад (FR-32), а читают их горутины драйвера,
// поэтому доступ под мьютексом: контрактный набор гоняется с -race.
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

// options собирает настройки по умолчанию: сутки на оба горизонта (FR-33).
func (c *clock) options() Options {
	return Options{Now: c.Now, MessageTTL: fullDay, ChannelTTL: fullDay}
}

// put повторяет то, что делает публикация: выдаёт mid, заполняет им сообщение
// и отдаёт хранилищу. Возвращает выданный идентификатор.
func put(t *testing.T, st Store, tenant, body string, expiry uint32, rcpt ...channel.Ref) protocol.MessageID {
	t.Helper()

	id, err := st.NextID(t.Context(), tenant)
	require.NoErrorf(t, err, "NextID(%q) обязан выдать идентификатор", tenant)

	msg := &pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    body,
		Expiry:  expiry,
		Created: uint32(id.Created().Unix()), //nolint:gosec // старшие 10 цифр mid — секунды, в uint32 они помещаются до 2106 года
	}
	require.NoErrorf(t, st.Append(t.Context(), tenant, msg, rcpt), "Append(%q, %q) обязан пройти", tenant, body)
	return id
}

// bodies вынимает тела сообщений: контракт сверяет именно их порядок и состав.
func bodies(msgs []*pb.OutgoingMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.GetBody())
	}
	return out
}

// privateRef — получатель или подписка без публичной части.
func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

// publicRef — получатель, адресованный публичным идентификатором: приватной
// части у такого адреса нет (Receiver.isPrivate = false оригинала).
func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

// pairRef — подписка на канал с публичным псевдонимом: два ключа индекса из
// одного элемента CHANNEL_ID.
func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

// digits печатает mid читаемо в сообщениях ассершнов.
func digits(ids []protocol.MessageID) string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return strings.Join(out, ", ")
}
