package transport

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// publicationRefused предупреждает о потере: PHP не читает отказ публикации (ADR-0004).
func (s *Server) publicationRefused(rq *request, err error) bool {
	if errors.Is(err, push.ErrNotExecuted) {
		return false
	}
	if errors.Is(err, tenant.ErrPublishUnauthorized) {
		s.publishAuthRefused(rq, err)
		return true
	}
	code, ok := protocol.CodeOf(err)
	if !ok {
		return false
	}
	id := ""
	if rq.tenant != nil {
		id = rq.tenant.ID
	}
	mode := "text"
	if rq.binary {
		mode = "protobuf"
	}
	s.metrics.PublicationRefused(id, int(code))
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, fmt.Sprintf("pub-refused/%s/%d", id, code),
		"публикация доверенного маршрута отвергнута",
		slog.Int("code", int(code)), slog.String("tenant", id), slog.String("mode", mode),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
	return true
}

func (s *Server) rateLimited(rq *request, sp spec, err error) {
	if !errors.Is(err, push.ErrTooManyRequests) {
		return
	}
	class := sp.class.String()
	s.metrics.RateLimited(class)
	if sp.name == config.RoutePub && rq.http.Method == http.MethodPost && s.publicationRefused(rq, err) {
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "rate/"+rq.tenant.ID+"/"+class,
		"запрос отклонён ограничителем частоты",
		slog.String("route", sp.name), slog.String("class", class),
		slog.String("tenant", rq.tenant.ID), slog.String("client", clientText(rq.client)))
}
