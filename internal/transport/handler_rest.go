package transport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Публичный канал проверяется до чтения тела недоверенного клиента (ADR-0045).
func (s *Server) handleCommands(w http.ResponseWriter, rq *request) error {
	sender, err := s.senderOf(rq)
	if err != nil {
		return err
	}

	body, err := s.readBody(w, rq.http)
	if err != nil {
		return err
	}
	if rq.trust == push.Trusted {
		if err = tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {
			return err
		}
	}

	batch := &pb.RequestBatch{}
	if err = protocol.DecodeFrame(body, batch); err != nil {
		return fmt.Errorf("%w: %v", push.ErrWrongRequestData, err)
	}

	plan, err := s.core.Prepare(push.PublishRequest{
		Tenant: rq.tenant,
		Trust:  rq.trust,
		Batch:  batch,
		Sender: sender,
	})
	if err != nil {
		return err
	}
	s.warnNotJSON(rq, plan.NotJSON())

	if plan.HasAnswer() {
		return answer(w, rq, plan)
	}
	return acknowledge(w, rq, plan)
}

func answer(w http.ResponseWriter, rq *request, plan *push.Plan) error {
	ctx, cancel := workContext(rq.http)
	defer cancel()
	batch, err := plan.Run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			rq.log.Debug("клиент ушёл до ответа на батч", slog.Any("error", err))
			return nil
		}
		return err
	}

	data, err := protocol.EncodeFrame(batch)
	if err != nil {
		return err
	}
	writeFrame(w, data)
	return nil
}

func acknowledge(w http.ResponseWriter, rq *request, plan *push.Plan) error {
	ackReceipt(w, rq.log)

	if _, err := plan.Run(context.WithoutCancel(rq.http.Context())); err != nil {
		publishFailed(rq.log, err)
	}
	return nil
}

// publishFailed не повторяет error ядра для ErrNotExecuted.
func publishFailed(log *slog.Logger, err error) {
	if errors.Is(err, push.ErrNotExecuted) {
		log.Debug("публикация не состоялась", slog.Any("error", err))
		return
	}
	log.Error("публикация не состоялась", slog.Any("error", err))
}

func (s *Server) senderOf(rq *request) (channel.ID, error) {
	if rq.trust == push.Trusted {
		return channel.ID{}, nil
	}

	refs, err := rq.tenant.Verifier().ParseChannelID(rq.query.Get(paramChannelID), true)
	if err == nil {
		if id := publicOf(refs); !id.IsZero() {
			return id, nil
		}
		err = errors.New("публичной части нет ни у одного канала списка")
	}

	s.metrics.ClientInputRejected(InputNoPublicChannel)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "rest-4012/"+rq.tenant.ID,
		"публичный канал соединения не определён", slog.Any("error", err))
	return channel.ID{}, fmt.Errorf("%w: %v", push.ErrPublicChannelRequired, err)
}
