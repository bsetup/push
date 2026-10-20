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

// Журнал go-redis — в журнал процесса (П6-11). Библиотека пишет свои
// сообщения (неудавшееся подключение, сброшенное соединение pub/sub) в stderr
// собственным логгером мимо slog: в JSON-журнале такая строка не несёт ни
// уровня, ни структуры. Логгер библиотеки глобальный, поэтому и замена одна
// на процесс — при сборке первого клиента.

// adoptLog ставит логгер библиотеки ровно один раз.
var adoptLog sync.Once

// libraryRepeats — прореживатель сообщений go-redis: один на процесс, как и
// сам логгер библиотеки. Указателем, а не значением: тест заводит свежий, и
// горутины клиентов соседних тестов читают его одновременно.
var libraryRepeats atomic.Pointer[logrepeat.Repeats]

func init() { libraryRepeats.Store(logrepeat.New(logrepeat.DefaultWindow, nil)) }

// useProcessLog направляет сообщения go-redis в slog.Default() — в тот логгер,
// который DI-корень делает логгером процесса (slog.SetDefault в app.Run).
func useProcessLog() {
	adoptLog.Do(func() { goredis.SetLogger(libraryLog{}) })
}

// libraryLog — логгер go-redis поверх slog. Уровень — warn: библиотека
// сообщает о деградации, а отказ операции порта и без того возвращается
// ошибкой и пишется вызывающим. При недоступном Redis библиотека повторяет
// одно и то же на каждую попытку подключения — записи прореживаются по строке
// формата (logrepeat).
type libraryLog struct{}

func (libraryLog) Printf(ctx context.Context, format string, v ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	libraryRepeats.Load().Log(ctx, slog.Default(), slog.LevelWarn, "go-redis/"+format, "сообщение go-redis",
		slog.String("message", fmt.Sprintf(format, v...)))
}
