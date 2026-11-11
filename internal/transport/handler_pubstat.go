package transport

import (
	"errors"
	"log/slog"
	"net/http"

	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// handleChannelStats — присутствие каналов: GET /pub/ (FR-52,
// docs/compatibility.md §1.4). Маршрут доверенный, поэтому подпись приватного
// канала на нём не проверяется (§3.5).
//
// Запрос собирается той же командой channelStats, что приходит протобуфом:
// у оригинала оба пути сходятся в Application.getChannelStats
// (routing.js:132-159), и здесь сходятся тоже — иначе проверки каналов и лимит
// max_channels_per_request пришлось бы описывать во второй раз (NFR-12).
func (s *Server) handleChannelStats(w http.ResponseWriter, rq *request) error {
	s.counters.Request(commandChannelStats)

	// Чтение присутствия отменяет уход клиента, но не остановка процесса:
	// иначе запрос, застигнутый ею, получил бы «все не в сети» (workContext).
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
		// Недостижимо: у команды channelStats ответ есть всегда. Молчаливого
		// пустого тела на этом маршруте всё же быть не должно (NFR-13).
		return errors.New("ответ команды channelStats не собран")
	}
	return writeResponse(w, rq, batch.GetResponses()[0])
}

// statsChannels — каналы запроса. Спрашивается только приватная часть: пара
// private:public даёт один ChannelId с isPrivate = true, а не два
// (routing.js:149-155).
//
// Список, не прошедший грамматику или подпись пары, схлопывается в пустой, а не
// в отказ разбора: у оригинала parseChannels возвращает [] на любой беде
// (connection.js:82-115), и отвечает поэтому 4017 «каналов нет», а не 4010.
// Молчать о самой беде всё же нельзя (NFR-13).
func statsChannels(rq *request) []*pb.ChannelId {
	refs, err := rq.tenant.Verifier().ParseChannelID(searchParams(rq.http).Get(paramChannelID), false)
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
