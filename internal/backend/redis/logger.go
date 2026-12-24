package redis

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/logrepeat"
)

// Логгер go-redis глобален; без подмены библиотека пишет в stderr
// мимо структурированного журнала процесса.

var adoptLog sync.Once

// libraryRepeats подменяется тестом при одновременном чтении
// горутинами клиентов.
var libraryRepeats atomic.Pointer[logrepeat.Repeats]

func init() { libraryRepeats.Store(logrepeat.New(logrepeat.DefaultWindow, nil)) }

func useProcessLog() {
	adoptLog.Do(func() { goredis.SetLogger(libraryLog{}) })
}

// libraryLog пишет warn: отказ операции отдельно регистрирует
// вызывающий код.
type libraryLog struct{}

func (libraryLog) Printf(ctx context.Context, format string, v ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	libraryRepeats.Load().Log(ctx, slog.Default(), slog.LevelWarn, "go-redis/"+format, "сообщение go-redis",
		slog.String("message", fmt.Sprintf(format, v...)))
}
