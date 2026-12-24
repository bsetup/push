package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

const (
	msgPublishAuthRefused = "публикация отвергнута: право публиковать в арендатора не доказано"
	msgPublishAuthUnnamed = "отказ защиты публикации без причины: проверка разошлась с моделью"
	msgTenantRefused      = "публикация отвергнута: арендатор не определён"
)

const (
	causeLogin         = "login"
	causeCloudClientID = "cloud_client_id"
)

// На недоверенных маршрутах Authorization может принадлежать nginx (ADR-0075).
func credentials(rq *request) tenant.Credentials {
	if rq.trust != push.Trusted {
		return tenant.Credentials{}
	}
	c := tenant.Credentials{Signature: rq.signature}
	if rq.http.Method == http.MethodGet {
		c.SignsChannelID, c.ChannelID = true, rq.query.Get(paramChannelID)
	}
	if user, password, ok := rq.http.BasicAuth(); ok {
		c.User, c.Password = user, tenant.Secret(password)
	}
	return c
}

func (s *Server) refusePublisher(w http.ResponseWriter, rq *request, sp spec, c tenant.Credentials) bool {
	if sp.trust != push.Trusted {
		return false
	}
	err := tenant.AuthorizePublisher(rq.tenant, c)
	if err == nil {
		return false
	}
	s.publishAuthRefused(rq, err)
	writeCode(w, failCode(rq.log, err))
	return true
}

func (s *Server) publishAuthRefused(rq *request, err error) {
	var refusal tenant.PublishRefusal
	if !errors.As(err, &refusal) {
		if errors.Is(err, tenant.ErrPublishUnauthorized) {
			rq.log.Error(msgPublishAuthUnnamed, slog.String("tenant", rq.tenant.ID), slog.Any("error", err))
		}
		return
	}
	id, reason := rq.tenant.ID, string(refusal.Reason)
	s.metrics.PublishAuthRefused(id, reason)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-auth/"+id+"/"+reason, msgPublishAuthRefused,
		slog.String("tenant", id), slog.String("reason", reason), slog.String("method", rq.http.Method),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
}

func (s *Server) tenantRefused(rq *request, code protocol.Code, err error) {
	if rq.trust != push.Trusted || !tenantRefusal(err) {
		return
	}
	attrs := []slog.Attr{slog.String("route", rq.route), slog.Int("code", int(code))}
	if cause := refusalCause(err); cause != "" {
		attrs = append(attrs, slog.String("cause", cause))
	}
	attrs = append(attrs, slog.String("client", clientText(rq.client)), slog.Any("error", err))
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "publish-tenant/"+rq.route, msgTenantRefused, attrs...)
}

func tenantRefusal(err error) bool {
	return errors.Is(err, tenant.ErrUnknownTenant) || errors.Is(err, tenant.ErrTenantRequired)
}

func refusalCause(err error) string {
	switch {
	case errors.Is(err, tenant.ErrRefusedByLogin):
		return causeLogin
	case errors.Is(err, tenant.ErrRefusedByCloudClientID):
		return causeCloudClientID
	}
	return ""
}
