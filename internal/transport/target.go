package transport

import (
	"log/slog"
	"net/http"
	"strings"

	"bsetup-push/internal/config"
)

const maxLoggedPath = 256

// withoutUserinfo удаляет секрет из absolute-form и authority-form перед записью в журнал.
func withoutUserinfo(path string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	scheme, rest := "", path
	if before, after, ok := strings.Cut(path, "://"); ok && !strings.ContainsAny(before, ":/@") {
		scheme, rest = before+"://", after
	}
	authority, tail := rest, ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		authority, tail = rest[:slash], rest[slash:]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return path
	}
	return scheme + authority[at+1:] + tail
}

func nonCanonical(r *http.Request) string {
	if r.Method == http.MethodOptions && target(r) == "*" {
		return ""
	}
	if err := config.CheckPath(rawPath(r)); err != nil {
		return err.Error()
	}
	return ""
}

func (s *Server) refuseTarget(w http.ResponseWriter, r *http.Request, reason string) {
	s.metrics.TargetRejected()

	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "target", "неканонический путь запроса отклонён",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("reason", reason),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	if isWebSocketUpgrade(r) {
		writeHandshakeRefusal(w, http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}
	writeText(w, http.StatusBadRequest, "")
}

func (s *Server) refuseHandshake(w http.ResponseWriter, r *http.Request, status int, text string) {
	s.metrics.WebSocketFailed(wsOpUpgrade)

	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "handshake", "апгрейд WebSocket отклонён",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("reason", text),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	writeHandshakeRefusal(w, status, text)
}

func writeHandshakeRefusal(w http.ResponseWriter, status int, text string) {
	h := w.Header()
	h.Set(headerConnection, "close")
	h.Set(headerContentType, "text/html")
	if text == wsVersionRefusal {
		h.Set("Sec-WebSocket-Version", wsVersions)
	}
	w.WriteHeader(status)
	// Отказ записи — ушедший клиент: соединение закрывается и так.
	_, _ = w.Write([]byte(text))
}
