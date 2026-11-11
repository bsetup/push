package push

import (
	"context"
	"errors"
	"fmt"
	"math"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
)

// Plan — проверенный батч, готовый к исполнению. Двухфазная форма существует
// ради порядка операций, а не ради красоты: транспорт обязан отдать ACK приёма
// после проверки батча и до публикации (ADR-0004, docs/compatibility.md §1.4),
// а решить, можно ли вообще отвечать ACK, нельзя не зная состава команд — это
// правило ядра, а не транспорта (NFR-12).
type Plan struct {
	core *Core
	req  PublishRequest
	cmds []command

	// notJSON — сколько сообщений батча несут тело не одним JSON-значением;
	// бывают только у доверенного источника (ADR-0057).
	notJSON int
}

// Prepare проверяет батч целиком и ни одного драйвера не касается: модель
// доверия (FR-08–FR-12), лимиты (FR-34, ADR-0032) и тела недоверенной
// публикации (ADR-0057). Отказ здесь случается до первой записи — и до того,
// как транспорт ответил приёмом.
func (c *Core) Prepare(req PublishRequest) (*Plan, error) {
	if req.Tenant == nil {
		return nil, errors.New("арендатор запроса не определён")
	}
	// Публичный канал соединения проверяется раньше пустоты батча: оригинал
	// отвечает 4012 ещё до разбора тела (docs/compatibility.md §5.2), и на
	// /rest/ с неразбираемым телом наблюдаем именно этот порядок.
	if req.Trust == Untrusted && req.Sender.IsZero() {
		return nil, fmt.Errorf("%w: недоверенное соединение обязано иметь публичный канал", ErrPublicChannelRequired)
	}
	if len(req.Batch.GetRequests()) == 0 {
		return nil, fmt.Errorf("%w: в батче нет ни одного запроса", ErrWrongRequestData)
	}

	cmds, err := c.plan(req)
	if err != nil {
		return nil, err
	}
	notJSON, err := checkBodies(req.Trust, cmds)
	if err != nil {
		return nil, err
	}
	return &Plan{core: c, req: req, cmds: cmds, notJSON: notJSON}, nil
}

// HasAnswer сообщает, есть ли по батчу чем ответить. Свойство состава команд, а
// не результата исполнения: ответ имеют channelStats и serverStats, публикация
// не имеет — издатель узнаёт об успехе только по коду HTTP (ADR-0004). Пустой
// ответ команды, у которой ответ предусмотрен, этого свойства не меняет: кадр
// уходит и тогда, когда ответить по существу нечем.
func (p *Plan) HasAnswer() bool {
	for _, cmd := range p.cmds {
		switch cmd.request.GetCommand().(type) {
		case *pb.Request_ChannelStats, *pb.Request_ServerStats:
			return true
		}
	}
	return false
}

// Run исполняет проверенный батч и ждёт исполнения его публикаций. Отказать
// здесь может только конвейер арендатора — очередь полна или хранилище не
// выдало mid, — остальное проверено в Prepare. Отмена ctx прерывает ожидание,
// но не исполнение: публикации уже в очереди (ADR-0039).
func (p *Plan) Run(ctx context.Context) (*pb.ResponseBatch, error) {
	return p.core.execute(ctx, p.req, p.cmds)
}

// command — разобранный элемент батча. Разбор идёт до исполнения целиком:
// число сообщений и сумма каналов считаются по батчу, и отказ обязан
// случиться до записи первого сообщения (ADR-0032). Заодно это избавляет от
// второй проверки подписей — HMAC на каждого получателя считается ровно один
// раз.
type command struct {
	request  *pb.Request
	messages []outgoing
	channels []channel.Ref
}

// outgoing — сообщение вместе с разобранными получателями.
type outgoing struct {
	src  *pb.IncomingMessage
	rcpt []channel.Ref
}

// channelSource — то общее, что есть у Receiver и ChannelId: оба несут id,
// признак приватности и подпись, и проверяются одинаково — у оригинала это
// один и тот же validateChannels и для публикации, и для channelStats.
type channelSource interface {
	GetId() []byte
	GetIsPrivate() bool
	GetSignature() []byte
}

// plan разбирает и проверяет батч целиком: модель доверия (FR-08–FR-11) и
// лимиты (FR-34, ADR-0032). Пределов три: сообщений — суммой по батчу, каналов
// — на каждый список (получатели одного IncomingMessage, каналы одного
// channelStats), как у оригинала, и суммы каналов по батчу — произведением
// первых двух.
func (c *Core) plan(req PublishRequest) ([]command, error) {
	limits := c.limitsOf(req.Tenant)
	var (
		cmds     []command
		messages int
		channels int
	)
	perList := limits.MaxChannelsPerRequest
	total := batchChannelLimit(limits)

	for _, r := range req.Batch.GetRequests() {
		cmd := command{request: r}

		switch body := r.GetCommand().(type) {
		case *pb.Request_IncomingMessages:
			// Число сообщений — раньше их получателей: validateMessages
			// оригинала сравнивает messages.length с пределом до цикла
			// validateChannels (application.js:399-414). Сумма по батчу
			// (ADR-0032) растёт запросом целиком, поэтому первый Request
			// решает так же, как у оригинала (П2-04).
			msgs := body.IncomingMessages.GetMessages()
			messages += len(msgs)
			if messages > limits.MaxMessagesPerRequest {
				return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)
			}
			for _, m := range msgs {
				rcpt, err := validateChannels(req, m.GetReceivers(), perList)
				if err != nil {
					return nil, err
				}
				channels += len(rcpt)
				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})
			}

		case *pb.Request_ChannelStats:
			refs, err := validateChannels(req, body.ChannelStats.GetChannels(), perList)
			if err != nil {
				return nil, err
			}
			channels += len(refs)
			cmd.channels = refs

		case *pb.Request_ServerStats:
			// Недоверенному команда недоступна (FR-09). Доверенному отвечает
			// шов ServerStats: сама статистика — из internal/stats (шаг 12).
			if req.Trust == Untrusted {
				return nil, fmt.Errorf("%w: serverStats недоступен недоверенному источнику", ErrCommandNotAllowed)
			}

		case *pb.Request_Registration:
			// registration не доступен никому, а не только недоверенному:
			// обработчика этой команды у нас нет вовсе, а поле в схеме
			// сохранено ради побайтового соответствия .proto
			// (docs/compatibility.md §7.3).
			return nil, fmt.Errorf("%w: команда registration не реализована", ErrCommandNotAllowed)

		default:
			// Пустой oneof: protobufjs отдаёт команду undefined, и оригинал
			// отвечает на неё тем же 4013, что на неразобранное тело
			// (application.js:318-327), — а не 4015: тот у него только у
			// команды-строки без обработчика (П2-04).
			return nil, fmt.Errorf("%w: oneof command не заполнен", ErrWrongRequestData)
		}

		if channels > total {
			return nil, fmt.Errorf("%w: больше %d по всему батчу", ErrTooManyChannels, total)
		}
		cmds = append(cmds, cmd)
	}
	return cmds, nil
}

// batchChannelLimit — предел суммы каналов по батчу: сообщений в нём не больше
// max_messages_per_request, у каждого не больше max_channels_per_request
// получателей, и тот же потолок распространяется на каналы channelStats,
// которые сообщениями не считаются (ADR-0032). Произведение, не умещающееся в
// int, означает «без предела» — переполнение превратило бы его в отказ всему.
func batchChannelLimit(l config.Limits) int {
	m, ch := l.MaxMessagesPerRequest, l.MaxChannelsPerRequest
	if m > 0 && ch > math.MaxInt/m {
		return math.MaxInt
	}
	return m * ch
}

// validateChannels проверяет список каналов по модели доверия и переводит его
// в адреса. Проверки идут в том же порядке, что у оригинала: пустой список,
// длина списка против max_channels_per_request, затем каждый канал по
// отдельности — у доверенного длина идентификатора (4019), у недоверенного
// приватность (4020) и подпись (4021) (application.js:429-470).
//
// Длина идентификатора у недоверенного проверяется последней, хотя оригинал
// не проверяет её вовсе: канал с сошедшейся подписью и идентификатором не в
// 16 байт он принял бы, а у нас его нечем представить — канал это ровно 16
// байт. Подписать такой идентификатор может только портал, настоящих он не
// выдаёт; всё прочее отвечает тем же кодом, что у оригинала (П2-04).
func validateChannels[T channelSource](req PublishRequest, list []T, limit int) ([]channel.Ref, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("%w: список каналов пуст", ErrNoChannels)
	}
	if len(list) > limit {
		return nil, fmt.Errorf("%w: %d в одном списке при пределе %d", ErrTooManyChannels, len(list), limit)
	}

	refs := make([]channel.Ref, 0, len(list))
	for _, item := range list {
		if req.Trust == Untrusted {
			if item.GetIsPrivate() {
				return nil, fmt.Errorf("%w: канал %s", ErrPrivateChannelNotAllowed, channelText(item.GetId()))
			}
			if !req.Tenant.Verifier().VerifyPublicReceiver(item.GetId(), item.GetSignature()) {
				return nil, fmt.Errorf("%w: канал %s", ErrInvalidChannelSignature, channelText(item.GetId()))
			}
		}
		id, err := channel.IDFromBytes(item.GetId())
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannelID, err)
		}
		refs = append(refs, refOf(id, item.GetIsPrivate()))
	}
	return refs, nil
}

// channelText — идентификатор канала для текста отказа. Его присылает клиент, и
// длина ничем не ограничена, кроме тела запроса: в ошибку и журнал идёт не
// больше 16 байт в hex, дальше — «…».
func channelText(id []byte) string {
	if len(id) > len(channel.ID{}) {
		return fmt.Sprintf("%x…", id[:len(channel.ID{})])
	}
	return fmt.Sprintf("%x", id)
}

// refOf — адрес канала так, как его понимают Store, Presence и hub: приватный
// получатель адресуется приватной частью Ref, публичный — публичной. Одна
// часть, а не две: Receiver.isPrivate оригинала — это выбор пространства, а не
// пара идентификаторов.
func refOf(id channel.ID, private bool) channel.Ref {
	if private {
		return channel.Ref{Private: id}
	}
	return channel.Ref{Public: id, HasPublic: true}
}
