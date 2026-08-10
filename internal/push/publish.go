package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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

// execute исполняет уже проверенный батч. Отказать здесь может только выдача
// идентификатора: остальное проверено до входа.
func (c *Core) execute(ctx context.Context, req PublishRequest, cmds []command) (*pb.ResponseBatch, error) {
	out := &pb.ResponseBatch{}
	for _, cmd := range cmds {
		switch cmd.request.GetCommand().(type) {
		case *pb.Request_IncomingMessages:
			for _, m := range cmd.messages {
				if err := c.publishMessage(ctx, req, m); err != nil {
					return nil, err
				}
			}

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
	return out, nil
}

// publishMessage — путь одного сообщения: идентификатор, рассылка локальным
// подписчикам, конверт остальным инстансам и лишь затем запись
// (docs/architecture.md §7.1).
func (c *Core) publishMessage(ctx context.Context, req PublishRequest, m outgoing) error {
	// Считается сообщение, дошедшее до публикации, — не пришедшее в запросе:
	// у оригинала счётчик стоит внутри publish, за проверкой получателей
	// (application.js:172-178).
	c.counters.Message(m.src.GetType())

	start := time.Now()
	id, err := c.store.NextID(ctx, req.Tenant.ID)
	c.observeStore(StoreOpNextID, start, err)
	if err != nil {
		// Без mid сообщение бесполезно клиенту: именно им он продолжит
		// докачку. Выдавать собственный идентификатор в обход хранилища
		// нельзя — он обязан быть монотонным для всего арендатора (ADR-0002).
		c.metrics.Published(req.Tenant.ID, false)
		return fmt.Errorf("выдача mid арендатору %q: %w", req.Tenant.ID, err)
	}

	msg := &pb.OutgoingMessage{
		Id:   id.Bytes(),
		Body: m.src.GetBody(),
		// Потолок expiry действует уже здесь, при публикации
		// (docs/compatibility.md §9.1): живой подписчик и докачка обязаны
		// увидеть одно и то же значение (FR-29).
		Expiry:  clampExpiry(m.src.GetExpiry(), ttlSeconds(c.limitsOf(req.Tenant).MessageTTL.Duration())),
		Created: createdSeconds(id),
		Sender:  senderOf(req),
	}

	c.metrics.Delivered(req.Tenant.ID, c.hub.Broadcast(req.Tenant.ID, m.rcpt, msg))
	if err := c.bus.Publish(ctx, Envelope{
		Origin:  c.origin,
		Tenant:  req.Tenant.ID,
		Rcpt:    m.rcpt,
		Message: msg,
	}); err != nil {
		// Межинстансная доставка потеряна, локальная — состоялась
		// (docs/architecture.md §9).
		c.metrics.DriverFailed(DriverBus, busOpPublish)
		c.log.Error("публикация на шину не удалась",
			slog.String("tenant", req.Tenant.ID), slog.Any("error", err))
	}

	// Публикация состоялась: mid выдан, живые подписчики получили сообщение.
	// Запись в хранилище идёт следом и на этот исход уже не влияет — издатель
	// о её отказе не узнаёт никогда (ADR-0004).
	c.metrics.Published(req.Tenant.ID, true)

	if msg.GetExpiry() == 0 {
		// Эфемерное сообщение получает mid и уходит живым подписчикам, но в
		// хранилище не попадает и по курсору не докачивается (FR-28).
		return nil
	}
	c.appendAsync(ctx, req.Tenant.ID, msg, m.rcpt)
	return nil
}

// appendAsync записывает сообщение, не задерживая ответ издателю (ADR-0004).
func (c *Core) appendAsync(ctx context.Context, tenantID string, msg *pb.OutgoingMessage, rcpt []channel.Ref) {
	// Контекст запроса умрёт вместе с ответом, а запись обязана дожить:
	// отменять её вместе с ответом означало бы терять историю на каждой
	// публикации — ответ уходит раньше записи по определению. Значения
	// контекста (логгер с request_id) при этом сохраняются.
	ctx = context.WithoutCancel(ctx)

	c.writes.Add(1)
	go func() {
		defer c.writes.Done()
		start := time.Now()
		err := c.store.Append(ctx, tenantID, msg, rcpt)
		c.observeStore(StoreOpAppend, start, err)
		if err != nil {
			c.log.Error("сообщение не записано в хранилище",
				slog.String("tenant", tenantID), slog.Any("error", err))
		}
	}()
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
