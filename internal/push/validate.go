package push

import (
	"fmt"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

// command — разобранный элемент батча. Разбор идёт до исполнения целиком:
// лимиты считаются по батчу, и отказ обязан случиться до записи первого
// сообщения (ADR-0010). Заодно это избавляет от второй проверки подписей —
// HMAC на каждого получателя считается ровно один раз.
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
// лимиты по всем Request разом (FR-34).
func (c *Core) plan(req PublishRequest) ([]command, error) {
	limits := c.limitsOf(req.Tenant)
	var (
		cmds     []command
		messages int
		channels int
	)

	for _, r := range req.Batch.GetRequests() {
		cmd := command{request: r}

		switch body := r.GetCommand().(type) {
		case *pb.Request_IncomingMessages:
			for _, m := range body.IncomingMessages.GetMessages() {
				messages++
				if messages > limits.MaxMessagesPerRequest {
					return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyMessages, limits.MaxMessagesPerRequest)
				}
				rcpt, err := validateChannels(req, m.GetReceivers())
				if err != nil {
					return nil, err
				}
				channels += len(rcpt)
				cmd.messages = append(cmd.messages, outgoing{src: m, rcpt: rcpt})
			}

		case *pb.Request_ChannelStats:
			refs, err := validateChannels(req, body.ChannelStats.GetChannels())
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
			return nil, fmt.Errorf("%w: oneof command не заполнен", ErrWrongRequestCommand)
		}

		if channels > limits.MaxChannelsPerRequest {
			return nil, fmt.Errorf("%w: больше %d за один запрос", ErrTooManyChannels, limits.MaxChannelsPerRequest)
		}
		cmds = append(cmds, cmd)
	}
	return cmds, nil
}

// validateChannels проверяет список каналов по модели доверия и переводит его
// в адреса. Проверки идут в том же порядке, что у оригинала: пустой список,
// затем каждый канал по отдельности.
//
// Длина идентификатора проверяется у обоих источников, хотя оригинал делает
// это только в доверенной ветке: короткий идентификатор недоверенного дальше
// по стеку нечем представить — канал это ровно 16 байт, — поэтому отказ
// неизбежен, и он честнее кодом 4019, чем 4021 «подпись не сошлась».
func validateChannels[T channelSource](req PublishRequest, list []T) ([]channel.Ref, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("%w: список каналов пуст", ErrNoChannels)
	}

	refs := make([]channel.Ref, 0, len(list))
	for _, item := range list {
		id, err := channel.IDFromBytes(item.GetId())
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannelID, err)
		}

		if req.Trust == Untrusted {
			if item.GetIsPrivate() {
				return nil, fmt.Errorf("%w: канал %s", ErrPrivateChannelNotAllowed, id)
			}
			if !req.Tenant.Verifier().VerifyPublicReceiver(id, item.GetSignature()) {
				return nil, fmt.Errorf("%w: канал %s", ErrInvalidChannelSignature, id)
			}
		}
		refs = append(refs, refOf(id, item.GetIsPrivate()))
	}
	return refs, nil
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
