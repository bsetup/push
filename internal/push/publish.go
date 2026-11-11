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

// PublishRequest — запрос к ядру: батч команд от источника известной
// доверенности. Транспорт разбирает тело и определяет арендатора, а решает всё
// остальное ядро (NFR-12).
type PublishRequest struct {
	// Tenant — арендатор запроса: его ключ проверяет подписи, его лимиты
	// действуют, его данные адресуются (FR-43, FR-44).
	Tenant *tenant.Tenant

	// Trust — доверенность маршрута, с которого пришёл запрос (FR-08).
	Trust Trust

	// Batch — тело запроса. У легаси-текстового маршрута батч собирает
	// транспорт: ядро одинаково работает с обоими форматами.
	Batch *pb.RequestBatch

	// Sender — публичный канал соединения недоверенного источника: сервер
	// подставит его в Sender.id (FR-12). Доверенному не нужен.
	Sender channel.ID
}

// Publish исполняет батч и возвращает ответы тех команд, у которых они есть.
// Публикация сообщений ответа не имеет: издатель узнаёт об успехе только по
// коду HTTP, а об отказе записи — никак (ADR-0004).
//
// Форма для тех вызывающих, которым порядок «проверили — ответили — исполнили»
// не нужен: текстовая публикация отвечает ещё до разбора тела, а WebSocket-кадр
// шага 9 не отвечает приёмом вовсе. Бинарным маршрутам нужны обе фазы по
// отдельности — Prepare и Plan.Run.
func (c *Core) Publish(ctx context.Context, req PublishRequest) (*pb.ResponseBatch, error) {
	plan, err := c.Prepare(req)
	if err != nil {
		return nil, err
	}
	return plan.Run(ctx)
}

// execute исполняет уже проверенный батч: сообщения встают в конвейер
// арендатора одной группой (ADR-0039), команды с ответом отвечают здесь же, а
// возврат ждёт исполнения группы. Отказать может только конвейер — очередь
// полна, хранилище не зафиксировало сообщение или исход фиксации неизвестен
// (ADR-0040); остальное проверено до входа.
//
// Ожидание отменяется контекстом вызывающего, исполнение — нет: группа уже в
// очереди и исполнится без него.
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
		switch cmd.request.GetCommand().(type) {
		case *pb.Request_ChannelStats:
			out.Responses = append(out.Responses, c.channelStats(ctx, req, cmd))

		case *pb.Request_ServerStats:
			resp, err := c.ServerStats(ctx)
			if err != nil {
				// Команда разрешена, а ответить нечем — это отказ сервера, а
				// не запроса: молчать о нём нельзя (NFR-13).
				c.log.Error("ответ serverStats не собран", slog.Any("error", err))
				continue
			}
			out.Responses = append(out.Responses, resp)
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

// draftsOf собирает сообщения батча в порядке батча. Потолок expiry действует
// уже здесь (docs/compatibility.md §9.1): живой подписчик и докачка обязаны
// увидеть одно и то же значение (FR-29).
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
				kind: m.src.GetType(),
			})
		}
	}
	return drafts
}

// channelStats отвечает по каждому запрошенному каналу в порядке запроса.
// Недоступный Presence не отменяет ответ: каналы отвечают «не в сети»
// (docs/architecture.md §9).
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

// ServerStats — ответ команды serverStats: JSON статистики процессов, обёрнутый
// в Response. Метод экспортирован ради маршрута /server-stat/: у него нет ни
// батча, ни арендатора — запись описывает процесс, а не портал (§9.2), — но
// тело он обязан отдавать то же самое, что и команда. Собирать его в транспорте
// значило бы завести второе место, где эта форма определена (NFR-12).
func (c *Core) ServerStats(ctx context.Context) (*pb.Response, error) {
	if c.serverStats == nil {
		return nil, errors.New("источник статистики процессов не подключён")
	}
	body, err := c.serverStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("сбор статистики процессов: %w", err)
	}
	return &pb.Response{Command: &pb.Response_ServerStats{
		ServerStats: &pb.JsonResponse{Json: body},
	}}, nil
}

// senderOf — отправитель, проставленный сервером. Значение из запроса
// игнорируется всегда (FR-12).
func senderOf(req PublishRequest) *pb.Sender {
	if req.Trust == Trusted {
		return &pb.Sender{Type: pb.SenderType_BACKEND}
	}
	return &pb.Sender{Type: pb.SenderType_CLIENT, Id: req.Sender.Bytes()}
}

// clampExpiry ограничивает срок жизни сообщения сверху (FR-29).
func clampExpiry(expiry, ceiling uint32) uint32 {
	if ceiling > 0 && expiry > ceiling {
		return ceiling
	}
	return expiry
}

// createdSeconds — время создания из mid. Старшие десять цифр идентификатора —
// это секунды, и других часов у сообщения быть не должно (ADR-0002).
func createdSeconds(id protocol.MessageID) uint32 {
	return uint32(id.Created().Unix()) //nolint:gosec // секунды помещаются в uint32 до 2106 года, как и fixed32 схемы
}
