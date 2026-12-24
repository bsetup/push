package transport

import (
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

const (
	paramChannelID  = "CHANNEL_ID"
	paramClientID   = "clientId"
	paramMessageID  = "mid"
	paramBinaryMode = "binaryMode"
	paramToken      = "token"
	paramJSONRPC    = "jsonRpc"
	paramSignature  = "signature"
)

func binaryMode(q url.Values) bool {
	return q.Get(paramBinaryMode) == "true"
}

type spec struct {
	name    string
	trust   push.Trust
	class   push.RateClass
	limited bool

	exposeCursor bool
}

type request struct {
	http  *http.Request
	route string

	query url.Values

	binary bool

	signature string

	tenant *tenant.Tenant
	client netip.Addr
	log    *slog.Logger
	trust  push.Trust
}

// takeSubscription освобождает разбор query перед долгим ожиданием (ADR-0061).
func (rq *request) takeSubscription() (channels, mid string) {
	channels, mid = rq.query.Get(paramChannelID), rq.query.Get(paramMessageID)
	rq.query = nil
	return channels, mid
}

type handlerFunc func(w http.ResponseWriter, rq *request) error

// Арендатор нужен для max_payload, но его отказ следует за 413 и 4001.
// Право публикации проверяется до частоты, чтобы чужие попытки не тратили корзину.
func (s *Server) route(sp spec, h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := withRequestID(r.Context(), s.log, newRequestID())
		r = r.WithContext(ctx)

		if r.Method == http.MethodOptions {
			writePreflight(w)
			return
		}
		if sp.exposeCursor {
			w.Header().Set(headerExposeHeaders, headerLastMessageID)
		}

		q := searchParams(r)
		rq := &request{
			http: r, route: sp.name, query: q, binary: binaryMode(q), signature: q.Get(paramSignature),
			client: clientAddr(r, s.trusted), log: Logger(ctx), trust: sp.trust,
		}

		creds := credentials(rq)
		var tenantErr error
		rq.tenant, tenantErr = s.tenants.Resolve(ctx, tenant.Selector{
			Prefix:   tenantPrefix(r),
			ClientID: rq.query.Get(paramClientID),
			Host:     r.Host,
			User:     creds.User,
		})

		if !s.checkPayload(w, rq) {
			return
		}
		if s.rejectProtocolV5(w, rq, sp) {
			return
		}
		if tenantErr != nil {
			// Отказ определения арендатора считается здесь, а не в failCode:
			// тот отображает любой отказ и ничего не считает.
			if code, ok := protocol.CodeOf(tenantErr); ok {
				s.metrics.TenantRejected(int(code))
				s.tenantRefused(rq, code, tenantErr)
			}
			writeCode(w, failCode(rq.log, tenantErr))
			return
		}
		if s.refusePublisher(w, rq, sp, creds) {
			return
		}
		if sp.limited {
			if err := s.core.Allow(rq.tenant, sp.class, clientKey(rq.client)); err != nil {
				s.rateLimited(rq, sp, err)
				writeCode(w, failCode(rq.log, err))
				return
			}
		}

		if err := h(w, rq); err != nil {
			s.failRequest(w, rq, err)
		}
	})
}

// checkPayload дочитывает limit+1, чтобы клиент успел получить 413, а не обрыв записи.
func (s *Server) checkPayload(w http.ResponseWriter, rq *request) bool {
	r := rq.http
	limit := int64(s.core.MaxPayload(rq.tenant))
	if r.ContentLength > limit {
		// Непрочитанный хвост тела сбил бы следующий запрос на keep-alive.
		w.Header().Set(headerConnection, "close")
		s.drain(w, r, limit+1)
		s.bodyRefused(rq, InputBodyTooLarge, msgBodyTooLarge,
			slog.Int64("bytes", r.ContentLength), slog.Int64("limit", limit))
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return true
}

func diagnostic(rq *request) bool {
	if rq.tenant == nil {
		return false
	}
	return rq.tenant.Verifier().Diagnostic(rq.query.Get(paramChannelID))
}

func (s *Server) rejectProtocolV5(w http.ResponseWriter, rq *request, sp spec) bool {
	q := rq.query
	marker := ""
	switch {
	case q.Get(paramToken) != "":
		marker = paramToken
	case q.Get(paramJSONRPC) == "true":
		marker = paramJSONRPC
	default:
		return false
	}

	s.metrics.ProtocolV5Rejected()
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "v5/"+sp.name, "отклонён запрос протокола v5",
		slog.String("route", sp.name), slog.String("client", clientText(rq.client)), slog.String("marker", marker))
	writeCode(w, protocol.CodeProtocolV5NotSupported)
	return true
}
