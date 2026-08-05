package app

import (
	"context"
	"log/slog"
)

// loggerKey — приватный тип ключа контекста: чужой пакет не может ни
// подменить логгер запроса, ни случайно совпасть ключом.
type loggerKey struct{}

// WithRequestID возвращает контекст, несущий логгер с атрибутом request_id.
// Обработчики и всё, что ниже по стеку, достают его через Logger(ctx) — сам
// идентификатор не повторяется в каждом вызове записи (NFR-15). Сквозное
// протаскивание через HTTP-middleware появится в шаге 6.
func WithRequestID(ctx context.Context, logger *slog.Logger, id string) context.Context {
	return context.WithValue(ctx, loggerKey{}, logger.With(slog.String("request_id", id)))
}

// Logger возвращает логгер запроса из контекста; вне запроса — фоновые
// задачи, старт процесса — slog.Default().
func Logger(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}
