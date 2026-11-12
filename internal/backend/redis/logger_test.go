package redis

import (
	"bytes"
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

// Сообщения go-redis идут в журнал процесса, а не в stderr мимо него: в JSON-
// журнале systemd строка без уровня и без структуры не разбирается и теряется
// среди остальных (П6-11). Повод — неудавшееся подключение к закрытому порту:
// живой Redis для него не нужен.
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
