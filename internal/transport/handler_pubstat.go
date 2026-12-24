package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func (s *Server) handleChannelStats(w http.ResponseWriter, rq *request) error {
	ctx, cancel := workContext(rq.http)
	defer cancel()
	batch, err := s.core.Publish(ctx, push.PublishRequest{
		Tenant: rq.tenant,
		Trust:  rq.trust,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_ChannelStats{
				ChannelStats: &pb.ChannelStatsRequest{Channels: statsChannels(rq)},
			},
		}}},
	})
	if err != nil {
		return err
	}
	if len(batch.GetResponses()) != 1 {
		return errors.New("ответ команды channelStats не собран")
	}
	return writeResponse(w, rq, batch.GetResponses()[0])
}

func statsChannels(rq *request) []*pb.ChannelId {
	refs, err := rq.tenant.Verifier().ParseChannelID(rq.query.Get(paramChannelID), false)
	if err != nil {
		rq.log.Warn("список каналов не разобран, статистика соберётся по пустому списку",
			slog.Any("error", err))
		return nil
	}

	out := make([]*pb.ChannelId, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &pb.ChannelId{Id: ref.Private.Bytes(), IsPrivate: true})
	}
	return out
}
