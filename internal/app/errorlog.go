package app

import (
	"context"
	"log"
	"log/slog"
	"strings"

	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/stats"
)

// Поток ошибок TLS-рукопожатия прореживается, чтобы не затопить журнал;
// каждая ошибка учитывается счётчиком.

// Начало записи net/http задаёт её вид; хвост содержит адрес и детали клиента.
const serverErrorHeadWords = 3

type serverErrors struct {
	log     *slog.Logger
	repeats *logrepeat.Repeats
	metrics *stats.Metrics
}

func newServerErrors(logger *slog.Logger, metrics *stats.Metrics) serverErrors {
	return serverErrors{log: logger, repeats: logrepeat.New(logrepeat.DefaultWindow, nil), metrics: metrics}
}

func (e serverErrors) errorLog(listener string) *log.Logger {
	return log.New(serverErrorWriter{errors: e, listener: listener}, "", 0)
}

type serverErrorWriter struct {
	errors   serverErrors
	listener string
}

func (w serverErrorWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSuffix(string(p), "\n")
	w.errors.metrics.HTTPServerFailed(serverErrorKind(msg))
	// Контекста у записи нет: её пишет сама библиотека, вне запроса и до него.
	w.errors.repeats.Log(context.Background(), w.errors.log, slog.LevelError,
		w.listener+" "+serverErrorHead(msg), "ошибка HTTP-сервера",
		slog.String("listener", w.listener), slog.String("message", msg))
	return len(p), nil
}

func serverErrorHead(msg string) string {
	end := 0
	for range serverErrorHeadWords {
		next := strings.IndexByte(msg[end:], ' ')
		if next < 0 {
			return msg
		}
		end += next + 1
	}
	return msg[:end-1]
}

// net/http может добавить новые тексты ошибок; они учитываются как прочие.
func serverErrorKind(msg string) string {
	switch {
	case strings.HasPrefix(msg, "http: TLS handshake error"):
		return stats.ServerErrorTLSHandshake
	case strings.HasPrefix(msg, "http: panic serving"):
		return stats.ServerErrorPanic
	case strings.HasPrefix(msg, "http: Accept error"):
		return stats.ServerErrorAccept
	}
	return stats.ServerErrorOther
}
