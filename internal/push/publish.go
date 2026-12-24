package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

type PublishRequest struct {
	Tenant *tenant.Tenant

	Trust Trust

	Batch *pb.RequestBatch

	// Sender — публичный канал соединения недоверенного источника.
	Sender channel.ID
}

func (c *Core) Publish(ctx context.Context, req PublishRequest) (*pb.ResponseBatch, error) {
	plan, err := c.Prepare(req)
	if err != nil {
		return nil, err
	}
	return plan.Run(ctx)
}

// Отмена ожидания не отменяет исполнение уже поставленной в очередь
// группы: клиент мог уйти сразу за кадром (ADR-0039).
func (c *Core) execute(ctx context.Context, req PublishRequest, cmds []command) (*pb.ResponseBatch, error) {
	var g *group
	if drafts := c.draftsOf(req, cmds); len(drafts) > 0 {
		g = newGroup(drafts)
		if err := c.enqueue(req.Tenant.ID, g, req.Trust, true); err != nil {
			c.refuse(req.Tenant.ID, req.Trust, g, err)
			return nil, fmt.Errorf("%w: %w", ErrNotExecuted, err)
		}
	}

	out := &pb.ResponseBatch{}
	for _, cmd := range cmds {
		if cmd.request.GetChannelStats() != nil {
			out.Responses = append(out.Responses, c.channelStats(ctx, req, cmd))
		}
	}

	if g != nil {
		if err := g.wait(ctx); err != nil {
			if errors.Is(err, errWaitInterrupted) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", ErrNotExecuted, err)
		}
	}
	return out, nil
}

// Потолок expiry применяется до записи и рассылки, чтобы живые
// сообщения и докачка совпадали (FR-29).
func (c *Core) draftsOf(req PublishRequest, cmds []command) []draft {
	ttl := ttlSeconds(c.limitsOf(req.Tenant).MessageTTL.Duration())
	var drafts []draft
	for _, cmd := range cmds {
		for _, m := range cmd.messages {
			drafts = append(drafts, draft{
				msg: &pb.OutgoingMessage{
					Body:   m.src.GetBody(),
					Expiry: clampExpiry(m.src.GetExpiry(), ttl),
					Sender: senderOf(req),
				},
				rcpt: m.rcpt,
			})
		}
	}
	return drafts
}

func (c *Core) channelStats(ctx context.Context, req PublishRequest, cmd command) *pb.Response {
	ids := cmd.request.GetChannelStats().GetChannels()

	online, err := c.presence.Online(ctx, req.Tenant.ID, cmd.channels)
	if err != nil || len(online) != len(ids) {
		if err == nil {
			err = fmt.Errorf("драйвер ответил про %d каналов из %d", len(online), len(ids))
		}
		c.metrics.DriverFailed(DriverPresence, presenceOpOnline)
		c.log.Error("присутствие каналов не прочитано: отвечаем «не в сети»",
			slog.String("tenant", req.Tenant.ID), slog.Any("error", err))
		online = make([]bool, len(ids))
	}

	stats := make([]*pb.ChannelStats, 0, len(ids))
	for i, id := range ids {
		stats = append(stats, &pb.ChannelStats{
			Id:        id.GetId(),
			IsPrivate: id.GetIsPrivate(),
			IsOnline:  online[i],
		})
	}
	return &pb.Response{Command: &pb.Response_ChannelStats{
		ChannelStats: &pb.ChannelStatsResponse{Channels: stats},
	}}
}

func senderOf(req PublishRequest) *pb.Sender {
	if req.Trust == Trusted {
		return &pb.Sender{Type: pb.SenderType_BACKEND}
	}
	return &pb.Sender{Type: pb.SenderType_CLIENT, Id: req.Sender.Bytes()}
}

func clampExpiry(expiry, ceiling uint32) uint32 {
	if ceiling > 0 && expiry > ceiling {
		return ceiling
	}
	return expiry
}

func createdSeconds(id protocol.MessageID) uint32 {
	return uint32(id.Created().Unix()) //nolint:gosec // секунды помещаются в uint32 до 2106 года, как и fixed32 схемы
}
