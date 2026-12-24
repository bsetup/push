package transport

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

const headerMessageExpiry = "Message-Expiry"

func (s *Server) handlePublish(w http.ResponseWriter, rq *request) error {
	if rq.binary {
		err := s.handleCommands(w, rq)
		if err != nil {
			s.publicationRefused(rq, err)
		}
		return err
	}

	body, err := s.readBody(w, rq.http)
	if err != nil {
		return err
	}
	if err := tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {
		s.publicationRefused(rq, err)
		return err
	}

	ackReceipt(w, rq.log)

	if len(body) == 0 {
		rq.log.Warn("публиковать нечего: тело запроса пусто", slog.String("route", config.RoutePub))
		return nil
	}
	if err := s.publish(rq, nodeString(body)); err != nil &&
		!s.publicationRefused(rq, err) {
		publishFailed(rq.log, err)
	}
	return nil
}

// warnNotJSON предупреждает: браузер молча пропускает не-JSON (FR-23).
func (s *Server) warnNotJSON(rq *request, messages int) {
	if messages == 0 {
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "not-json/"+rq.tenant.ID,
		"тело публикации не разбирается как JSON, публикуется как есть", slog.Int("messages", messages))
}

func (s *Server) publish(rq *request, body string) error {
	refs, err := rq.tenant.Verifier().ParseChannelID(rq.query.Get(paramChannelID), false)
	if err != nil {
		return err
	}

	ctx := context.WithoutCancel(rq.http.Context())

	plan, err := s.core.Prepare(push.PublishRequest{
		Tenant: rq.tenant,
		Trust:  rq.trust,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{
					Receivers: receiversOf(refs),
					Body:      body,
					Expiry:    parseExpiry(rq.http.Header.Get(headerMessageExpiry)),
				}},
			}},
		}}},
	})
	if err != nil {
		return err
	}
	s.warnNotJSON(rq, plan.NotJSON())
	_, err = plan.Run(ctx)
	return err
}

// parseExpiry повторяет parseInt Node, включая байт NBSP 0xA0 (FR-28).
func parseExpiry(raw string) uint32 {
	for raw != "" && (raw[0] == 0xa0 || raw[0] == ' ' || raw[0] == '\t') {
		// Побайтно: TrimLeft сопоставляет невалидные байты как RuneError.
		raw = raw[1:]
	}
	if raw == "" || raw[0] == '-' {
		return 0
	}

	var value uint32
	for _, c := range []byte(strings.TrimPrefix(raw, "+")) {
		if c < '0' || c > '9' {
			break
		}
		digit := uint32(c - '0')
		if value > (math.MaxUint32-digit)/10 {
			// Потолок limits.message_ttl ниже uint32 (FR-29).
			return math.MaxUint32
		}
		value = value*10 + digit
	}
	return value
}

func receiversOf(refs []channel.Ref) []*pb.Receiver {
	out := make([]*pb.Receiver, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &pb.Receiver{Id: ref.Private.Bytes(), IsPrivate: true})
		if ref.HasPublic {
			out = append(out, &pb.Receiver{Id: ref.Public.Bytes()})
		}
	}
	return out
}
