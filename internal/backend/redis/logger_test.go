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

// lockedBuffer — журнал случая: go-redis пишет из своих горутин.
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

// logBuffer собирает записи лога драйвера: отказ, о котором знает только лог,
// проверяется по нему (NFR-13).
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

// has отвечает, была ли запись с таким сообщением.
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

// total — сколько всего было записей.
func (b *logBuffer) total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.records)
}

// count — сколько было записей с таким сообщением.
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

// Сообщения go-redis идут в журнал процесса (см. useProcessLog): строка из
// stderr не несёт в JSON-журнале ни уровня, ни структуры. Повод — неудавшееся
// подключение к закрытому порту, живой Redis не нужен.
func TestLibraryMessagesGoToProcessLog(t *testing.T) {
	var out lockedBuffer
	// Прореживатель свежий: соседние тесты пакета (за тегом backends) уже
	// подключались к закрытым портам, и запись той же строки формата в
	// пределах окна была бы законно подавлена.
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

// hasPrefix отвечает, была ли запись, сообщение которой начинается с prefix.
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
