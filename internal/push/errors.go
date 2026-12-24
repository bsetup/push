package push

import (
	"errors"

	"bsetup-push/internal/protocol"
)

// ErrNotExecuted уже записан ядром в журнал и метрику; вызывающий не повторяет запись.
var ErrNotExecuted = errors.New("публикация не исполнена")

var (
	ErrLastMessages = newError(protocol.CodeCouldNotGetLastMessages, "история сообщений не прочитана")

	ErrPublicChannelRequired = newError(protocol.CodePublicChannelIDRequired, "у соединения нет публичного канала")

	ErrWrongRequestData = newError(protocol.CodeWrongRequestData, "запрос не содержит команды")

	ErrBodyNotJSON = newError(protocol.CodeWrongRequestData, "тело сообщения не одно JSON-значение")

	ErrCommandNotAllowed = newError(protocol.CodeCommandNotAllowed, "команда недоступна источнику")

	ErrTooManyMessages = newError(protocol.CodeTooManyMessages, "в запросе слишком много сообщений")

	ErrNoChannels = newError(protocol.CodeNoChannelsFound, "в запросе нет ни одного канала")

	ErrTooManyChannels = newError(protocol.CodeTooManyChannels, "в запросе слишком много каналов")

	ErrInvalidChannelID = newError(protocol.CodeInvalidChannelID, "идентификатор канала не 16 байт")

	ErrPrivateChannelNotAllowed = newError(
		protocol.CodePrivateChannelNotAllowed,
		"приватный канал недоступен недоверенному источнику",
	)

	ErrInvalidChannelSignature = newError(protocol.CodeInvalidChannelSignature, "подпись публичного канала не сошлась")

	ErrEvicted = newError(protocol.CodeTooManyConnections, "соединение вытеснено лимитом соединений канала")

	ErrTooManyRequests = newError(protocol.CodeTooManyConnections, "превышена частота запросов")
)

type codedError struct {
	code   protocol.Code
	reason string
}

func newError(code protocol.Code, reason string) *codedError {
	return &codedError{code: code, reason: reason}
}

func (e *codedError) Error() string { return e.reason }

func (e *codedError) Code() protocol.Code { return e.code }
