package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/stats"
)

// Драйверы умеют собирать мусор, но сами себя не вызывают: периодический
// обход — дело процесса, а не ядра (ADR-0008). Цикл живёт, пока жив контекст.
func TestCollectGarbageLoopRunsUntilContextDone(t *testing.T) {
	st := &countingStore{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		collectGarbage(ctx, st, time.Millisecond, stats.NewMetrics(), slog.Default())
	}()

	require.Eventuallyf(t, func() bool { return st.calls() >= 2 }, 2*time.Second, time.Millisecond,
		"сборщик мусора обязан вызываться периодически, а не единожды")

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("цикл сборщика мусора обязан завершаться вместе с контекстом")
	}
}

// Отказ сборщика не останавливает цикл и не остаётся молчаливым (NFR-13):
// хранилище может быть временно недоступно, а обход обязан возобновиться.
func TestCollectGarbageLoopSurvivesDriverFailure(t *testing.T) {
	st := &countingStore{err: errors.New("хранилище недоступно")}
	out := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(out, nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go collectGarbage(ctx, st, time.Millisecond, stats.NewMetrics(), logger)

	require.Eventuallyf(t, func() bool { return st.calls() >= 2 }, 2*time.Second, time.Millisecond,
		"отказ сборщика не должен прекращать периодический обход")
	assert.Truef(t, strings.Contains(out.String(), "хранилище недоступно"),
		"отказ сборщика обязан попадать в лог, лог: %q", out.String())
}

// Отказ сборщика мусора виден не только логом: по счётчику видно, что
// хранилище недоступно уже несколько обходов подряд, — а лог такого вопроса не
// отвечает вовсе (NFR-13, NFR-16).
func TestCollectGarbageFailureIsCounted(t *testing.T) {
	st := &countingStore{err: errors.New("хранилище недоступно")}
	m := stats.NewMetrics()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go collectGarbage(ctx, st, time.Millisecond, m, discardLogger())

	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeHandler(t, m), `bsetup_push_driver_errors_total{driver="store",op="gc"}`)
	}, 2*time.Second, time.Millisecond, "отказ сборщика мусора обязан попадать в счётчик отказов драйвера")
}

// countingStore — хранилище, от которого циклу нужен только CollectGarbage.
// Остальные методы порта существуют, чтобы фейк оставался драйвером Store
// целиком: цикл принимает именно его, а не отдельный узкий интерфейс.
type countingStore struct {
	mu    sync.Mutex
	count int
	err   error
}

func (s *countingStore) CollectGarbage(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
	return 0, s.err
}

func (s *countingStore) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

func (s *countingStore) NextID(context.Context, string) (protocol.MessageID, error) {
	return protocol.MessageID{}, nil
}

func (s *countingStore) Append(context.Context, string, *pb.OutgoingMessage, []channel.Ref) error {
	return nil
}

func (s *countingStore) Since(context.Context, string, []channel.Ref, protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	return nil, nil
}

func (s *countingStore) LastID(context.Context, string, []channel.Ref) (protocol.MessageID, error) {
	return protocol.MessageID{}, nil
}

func (s *countingStore) Ping(context.Context) error { return nil }

func (s *countingStore) Close() error { return nil }

var _ io.Closer = (*countingStore)(nil)
