package hub

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/protocol"
)

// Медленный подписчик расплачивается за медлительность сам: его буфер
// переполняется, соединение закрывается, а рассылка остальным не страдает
// (ADR-0005, NFR-24–NFR-26). Оригинал такого механизма не имел вовсе —
// однопоточному Node накапливать очередь было некому.
func TestSlowSubscriberIsClosedAloneOnBufferOverflow(t *testing.T) {
	const buffer = 2
	h := New(Options{BufferBytes: buffer * protocol.NewOutgoing(message(body(0))).Size()})
	rcpt := []channel.Ref{privateRef(t, privA)}

	slow := h.Add(tenantA, rcpt, noLimit)
	fast := h.Add(tenantA, rcpt, noLimit)

	// Исправный подписчик вычитывается синхронно, после каждой рассылки: у
	// него никогда не копится больше одного сообщения при буфере в два.
	// Отдельная горутина-читатель здесь не годится — рассылка не ждёт её
	// вовсе, и при GOMAXPROCS=1 она не успевала проснуться: исправное
	// соединение переполнялось наравне с медленным, а тест ждал вечно.
	const count = buffer + 3
	for i := range count {
		h.Broadcast(tenantA, rcpt, message(body(i)))
		assert.Equalf(t, body(i), next(t, fast).GetBody(),
			"исправный подписчик обязан получить все %d сообщений по порядку", count)
	}

	require.Eventuallyf(t, func() bool { return slow.Reason() != ReasonActive }, time.Second, time.Millisecond,
		"переполнение буфера обязано закрыть медленное соединение, а не копить сообщения без предела")
	assert.Equalf(t, ReasonOverflow, slow.Reason(), "причина закрытия — переполнение буфера писателя")
	assert.Zerof(t, int(slow.Reason().Code()),
		"у переполнения буфера прикладного кода нет: механизма backpressure у оригинала не было")

	assert.Equalf(t, ReasonActive, fast.Reason(), "исправное соединение не должно пострадать от соседа по каналу")
}

// Переполнение буфера писателя обязано быть видно не только логом: график
// «медленные клиенты отваливаются» строится по счётчику, а не по гревшемуся
// логу (NFR-13, NFR-16, ADR-0005).
func TestBufferOverflowIsCounted(t *testing.T) {
	const buffer = 1
	m := &countingMetrics{}
	h := New(Options{BufferBytes: buffer * protocol.NewOutgoing(message("никто не читает")).Size(), Metrics: m})
	rcpt := []channel.Ref{privateRef(t, privA)}

	slow := h.Add(tenantA, rcpt, noLimit)
	for range buffer + 2 {
		h.Broadcast(tenantA, rcpt, message("никто не читает"))
	}

	require.Eventuallyf(t, func() bool { return slow.Reason() == ReasonOverflow }, time.Second, time.Millisecond,
		"тесту нужно закрытое переполнением соединение")
	assert.Equalf(t, 1, m.overflows(), "закрытие по переполнению буфера обязано увеличивать счётчик ровно один раз")
}

// countingMetrics — счётчик случая: реестр обязан сообщать о переполнении
// наружу, а не хранить его в себе.
type countingMetrics struct {
	mu      sync.Mutex
	count   int
	evicted int
}

func (m *countingMetrics) WriterOverflow() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count++
}

func (m *countingMetrics) ConnectionEvicted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evicted++
}

func (m *countingMetrics) evictions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evicted
}

func (m *countingMetrics) overflows() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count
}

// Лимит связей канала вытесняет самую старую связь, а новое соединение
// принимается всегда (FR-35). Клиенту вытеснение видно кодом 4029.
func TestOldestConnectionOfPublicChannelIsEvicted(t *testing.T) {
	const limit = 100
	h := New(Options{})
	subscription := []channel.Ref{pairRef(t, privA, pubA)}

	conns := make([]*Conn, 0, limit+1)
	for range limit + 1 {
		conns = append(conns, h.Add(tenantA, subscription, limit))
	}

	oldest, newest := conns[0], conns[limit]
	assert.Equalf(t, ReasonEvicted, oldest.Reason(), "при %d-й связи канала закрывается самая старая", limit+1)
	assert.Equalf(t, protocol.CodeTooManyConnections, oldest.Reason().Code(), "вытеснение видно клиенту кодом 4029")
	assert.Equalf(t, ReasonActive, newest.Reason(), "новое соединение принимается всегда, даже сверх лимита")

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("после вытеснения"))
	assert.Equalf(t, limit, sent, "после вытеснения на канале остаётся ровно %d связей", limit)
	assert.Equalf(t, "после вытеснения", next(t, newest).GetBody(), "принятое соединение обязано получать рассылку")
}

// Канал без публичной части лимитом не ограничивается: проверка оригинала
// живёт в ветке, где у канала есть publicId (docs/compatibility.md §9.1).
func TestChannelWithoutPublicPartIsNotLimited(t *testing.T) {
	const limit = 2
	h := New(Options{})
	subscription := []channel.Ref{privateRef(t, privA)}

	conns := make([]*Conn, 0, limit+1)
	for range limit + 1 {
		conns = append(conns, h.Add(tenantA, subscription, limit))
	}

	for i, c := range conns {
		assert.Equalf(t, ReasonActive, c.Reason(), "соединение №%d приватного канала не должно вытесняться", i+1)
	}
	assert.Equalf(t, limit+1, h.Broadcast(tenantA, subscription, message("всем")),
		"рассылка обязана дойти до всех %d связей приватного канала", limit+1)
}

// Реестр живёт под одновременной подпиской, отпиской и рассылкой из множества
// горутин: именно это и ловит -race (NFR-02), а однопоточный оригинал такого
// класса ошибок не проявлял в принципе.
func TestRegistryUnderConcurrentPublishAndSubscribe(t *testing.T) {
	const (
		subscribers = 32
		publishers  = 8
		rounds      = 50
	)
	h := New(Options{BufferBytes: 16 * protocol.NewOutgoing(message("под нагрузкой")).Size()})
	// Каналы разбираются здесь, в горутине теста: хелперы проверяют разбор
	// через require, а FailNow из чужой горутины не останавливает тест (СК-14).
	pairs := []channel.Ref{pairRef(t, privA, pubA), pairRef(t, privB, pubA)}
	targets := [][]channel.Ref{
		{privateRef(t, privA), publicRef(t, pubA)},
		{privateRef(t, privB), publicRef(t, pubA)},
	}

	var wg sync.WaitGroup
	for i := range subscribers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref := pairs[i%len(pairs)]
			for range rounds {
				c := h.Add(tenantA, []channel.Ref{ref}, noLimit)
				for range 4 {
					if o := c.Take(); o != nil {
						c.Release(o)
					}
				}
				h.Remove(c)
			}
		}()
	}
	for i := range publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rcpt := targets[i%len(targets)]
			for range rounds * len(targets) {
				h.Broadcast(tenantA, rcpt, message("под нагрузкой"))
			}
		}()
	}
	wg.Wait()

	assert.Zerof(t, h.Channels(),
		"после снятия всех соединений реестр обязан остаться пустым, без осиротевших записей")
}

// Вытеснение лимитом канала устраивает клиент — любой пользователь портала
// может открыть сколько угодно соединений своего канала, — и запись на каждое
// заливала бы журнал так же, как недоверенный вход транспорта (Ф-В3): одна
// запись на окно по причине и арендатору, следующая называет пропущенные,
// метрика считает каждое вытеснение.
func TestEvictionsAreThinnedButEachIsCounted(t *testing.T) {
	var out strings.Builder
	m := &countingMetrics{}
	h := New(Options{Metrics: m, Logger: slog.New(slog.NewTextHandler(&out, nil))})
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	h.repeats = logrepeat.New(logrepeat.DefaultWindow, func() time.Time { return now })
	pair := []channel.Ref{pairRef(t, privA, pubA)}

	const connections = 20
	for range connections {
		h.Add(tenantA, pair, 1)
	}
	assert.Equalf(t, connections-1, m.evictions(), "метрика считает каждое вытеснение")
	assert.Equalf(t, 1, strings.Count(out.String(), "соединение закрыто реестром"),
		"%d вытеснений подряд — одна запись на окно: %s", connections-1, out.String())

	now = now.Add(logrepeat.DefaultWindow)
	h.Add(tenantA, pair, 1)
	assert.Containsf(t, out.String(), fmt.Sprintf("suppressed=%d", connections-2),
		"запись следующего окна называет пропущенные: %s", out.String())
}
