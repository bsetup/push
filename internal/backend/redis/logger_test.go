package redis

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/logrepeat"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type logBuffer struct {
	mu      sync.Mutex
	records []map[string]any
}

func newLogBuffer() *logBuffer { return &logBuffer{} }

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

func (b *logBuffer) Write(p []byte) (int, error) {
	var rec map[string]any
	if err := json.Unmarshal(p, &rec); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.records = append(b.records, rec)
	return len(p), nil
}

func (b *logBuffer) has(msg string) bool { return b.count(msg) > 0 }

// record — первая запись с таким сообщением; nil — такой не было.
func (b *logBuffer) record(msg string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

func (b *logBuffer) total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.records)
}

func (b *logBuffer) count(msg string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, rec := range b.records {
		if rec["msg"] == msg {
			n++
		}
	}
	return n
}

func TestLibraryMessagesGoToProcessLog(t *testing.T) {
	var out lockedBuffer
	// Соседние тесты могли уже записать эту строку в окно прореживания.
	libraryRepeats.Store(logrepeat.New(logrepeat.DefaultWindow, nil))
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "тесту нужен свободный порт")
	address := ln.Addr().String()
	require.NoError(t, ln.Close())

	bus, err := NewBus(BusOptions{DSN: "redis://" + address, OpTimeout: 500 * time.Millisecond})
	require.NoErrorf(t, err, "драйвер собирается без связи с Redis (ADR-0035)")
	t.Cleanup(func() { _ = bus.Close() })

	require.Errorf(t, bus.Ping(t.Context()), "закрытый порт обязан отказать")
	require.Eventuallyf(t, func() bool {
		log := out.String()
		return strings.Contains(log, `"msg":"сообщение go-redis"`) && strings.Contains(log, "failed to dial")
	}, 5*time.Second, 10*time.Millisecond,
		"сообщение go-redis о неудавшемся подключении обязано прийти в журнал процесса, журнал: %s", out.String())
}

func (b *logBuffer) hasPrefix(prefix string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if msg, ok := rec["msg"].(string); ok && strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}
