package transport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
)

// loggerKey — приватный тип ключа контекста: чужой пакет не может ни подменить
// логгер запроса, ни случайно совпасть ключом.
type loggerKey struct{}

// withRequestID возвращает контекст, несущий логгер с атрибутом request_id.
// Обработчики и всё, что ниже по стеку, достают его через Logger(ctx) — сам
// идентификатор не повторяется в каждом вызове записи (NFR-15).
//
// Функция живёт в транспорте, а не в DI-корне: единственный её производитель —
// middleware на входе в обработчик (docs/development.md §4), а internal/app
// импортирует этот пакет ради роутера, и обратный импорт был бы циклом.
func withRequestID(ctx context.Context, logger *slog.Logger, id string) context.Context {
	return context.WithValue(ctx, loggerKey{}, logger.With(slog.String("request_id", id)))
}

// Logger возвращает логгер запроса из контекста; вне запроса — фоновые задачи,
// старт процесса — slog.Default().
func Logger(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

// newRequestID — идентификатор запроса. Восемь случайных байт: значение обязано
// быть различимым в логе, но не обязано быть ни угадываемым, ни уникальным
// глобально — оно живёт ровно один запрос.
func newRequestID() string {
	var raw [8]byte
	// rand.Read из crypto/rand не отказывает: с Go 1.24 он паникует при отказе
	// источника энтропии, и проверять ошибку здесь нечего.
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
