package transport

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"bsetup-push/internal/config"
)

type prefixKey struct{}

func splitPrefix(target string) (segment, rest string, ok bool) {
	path, _, _ := strings.Cut(target, "?")
	segment, _, ok = strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok {
		return "", "", false
	}
	return segment, target[1+len(segment):], true
}

func (rt *router) strip(r *http.Request) *http.Request {
	segment, rest, ok := splitPrefix(target(r))
	if !ok || !rt.known(segment) {
		return r
	}
	return withPrefix(r, segment, rest)
}

// withPrefix меняет RequestURI копии, не исходного запроса.
func withPrefix(r *http.Request, segment, rest string) *http.Request {
	r = r.WithContext(context.WithValue(r.Context(), prefixKey{}, segment))
	r.RequestURI = rest
	return r
}

func tenantPrefix(r *http.Request) string {
	segment, _ := r.Context().Value(prefixKey{}).(string)
	return segment
}

// loggedPath восстанавливает префикс для сопоставления с журналом прокси.
func loggedPath(r *http.Request) string {
	path := withoutUserinfo(rawPath(r))
	if segment := tenantPrefix(r); segment != "" {
		path = "/" + segment + path
	}
	if len(path) > maxLoggedPath {
		path = path[:maxLoggedPath]
	}
	return path
}

func (rt *router) missed(r *http.Request, routed func(*http.Request) bool) {
	if tenantPrefix(r) != "" {
		return
	}
	segment, rest, ok := splitPrefix(target(r))
	if ok && config.CheckTenantID(segment) == nil && routed(withPrefix(r, segment, rest)) {
		rt.unknownPrefix(r, segment)
	}
}

// Ключ не содержит префикс: сканер иначе получил бы запись на каждый.
func (s *Server) reportUnknownPrefix(r *http.Request, segment string) {
	s.metrics.TenantPrefixUnknown()
	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "prefix-unknown", "префикс пути не называет ни одного арендатора",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("prefix", segment),
		slog.String("client", clientText(clientAddr(r, s.trusted))))
}
