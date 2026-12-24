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

// Plan разделяет проверку и исполнение, чтобы транспорт ответил ACK
// между ними (ADR-0004).
type Plan struct {
	core *Core
	req  PublishRequest
	cmds []command

	notJSON int
}

func (c *Core) Prepare(req PublishRequest) (*Plan, error) {
	if req.Tenant == nil {
		return nil, errors.New("арендатор запроса не определён")
	}
	// Оригинал отвечает 4012 до проверки тела
	// (site/content/docs/compatibility/errors.md §5.2).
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

func (p *Plan) HasAnswer() bool {
	for _, cmd := range p.cmds {
		if cmd.request.GetChannelStats() != nil {
			return true
		}
	}
	return false
}

func (p *Plan) Run(ctx context.Context) (*pb.ResponseBatch, error) {
	return p.core.execute(ctx, p.req, p.cmds)
}

type command struct {
	request  *pb.Request
	messages []outgoing
	channels []channel.Ref
}

type outgoing struct {
	src  *pb.IncomingMessage
	rcpt []channel.Ref
}

type channelSource interface {
	GetId() []byte
	GetIsPrivate() bool
	GetSignature() []byte
}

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
			// Оригинал проверяет число сообщений до каналов
			// (application.js:399-414).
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
			return nil, fmt.Errorf("%w: команда serverStats не реализована", ErrCommandNotAllowed)

		case *pb.Request_Registration:
			return nil, fmt.Errorf("%w: команда registration не реализована", ErrCommandNotAllowed)

		default:
			// Пустой oneof даёт 4013, как undefined у оригинала
			// (application.js:318-327).
			return nil, fmt.Errorf("%w: oneof command не заполнен", ErrWrongRequestData)
		}

		if channels > total {
			return nil, fmt.Errorf("%w: больше %d по всему батчу", ErrTooManyChannels, total)
		}
		cmds = append(cmds, cmd)
	}
	return cmds, nil
}

// Переполнение произведения означает отсутствие предела (ADR-0032).
func batchChannelLimit(l config.Limits) int {
	m, ch := l.MaxMessagesPerRequest, l.MaxChannelsPerRequest
	if m > 0 && ch > math.MaxInt/m {
		return math.MaxInt
	}
	return m * ch
}

// Ошибка называет номер канала, не id: даже публичный id может быть
// чужим приватным (NFR-22). Длину недоверенного id проверяем дополнительно:
// оригинал её не проверяет (application.js:441-466).
func validateChannels[T channelSource](req PublishRequest, list []T, limit int) ([]channel.Ref, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("%w: список каналов пуст", ErrNoChannels)
	}
	if len(list) > limit {
		return nil, fmt.Errorf("%w: %d в одном списке при пределе %d", ErrTooManyChannels, len(list), limit)
	}

	refs := make([]channel.Ref, 0, len(list))
	for i, item := range list {
		if req.Trust == Untrusted {
			if item.GetIsPrivate() {
				return nil, fmt.Errorf("%w: элемент %d списка каналов", ErrPrivateChannelNotAllowed, i+1)
			}
			if !req.Tenant.Verifier().VerifyPublicReceiver(item.GetId(), item.GetSignature()) {
				return nil, fmt.Errorf("%w: элемент %d списка каналов", ErrInvalidChannelSignature, i+1)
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

func refOf(id channel.ID, private bool) channel.Ref {
	if private {
		return channel.Ref{Private: id}
	}
	return channel.Ref{Public: id, HasPublic: true}
}
