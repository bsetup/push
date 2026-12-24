package transport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
)

type loggerKey struct{}

func withRequestID(ctx context.Context, logger *slog.Logger, id string) context.Context {
	return context.WithValue(ctx, loggerKey{}, logger.With(slog.String("request_id", id)))
}

func Logger(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

func newRequestID() string {
	var raw [8]byte
	// rand.Read паникует при отказе источника, поэтому ошибка не проверяется.
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
