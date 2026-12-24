package push

import (
	"errors"

	"bsetup-push/internal/protocol"
)

// ErrNotExecuted — публикация отказала при исполнении в конвейере арендатора:
// очередь полна, хранилище не выдало mid, исход фиксации неизвестен.
// Прикладного кода у отказа нет: запрос верен, отказал конвейер. Ядро уже
// сообщило о нём журналом (logrepeat) и метрикой bsetup_push_publish_total,
// и вызывающий ту же запись не повторяет: при недоступном хранилище каждая
// публикация давала бы две записи об одном отказе.
var ErrNotExecuted = errors.New("публикация не исполнена")

// Отказы ядра. Каждый — прикладной код протокола, поэтому ошибка знает его
// сама (protocol.Coded): таблица errorCodes в internal/protocol назвать эти
// значения не может — push импортирует protocol ради MessageID и pb, и
// обратный импорт был бы циклом. Точка отображения от этого не раздваивается:
// транспорт спрашивает только protocol.CodeOf (NFR-12, см. failCode).
//
// Тексты кодов принадлежат внешнему контракту и живут в protocol; здесь —
// причина отказа по-русски, для лога.
var (
	// ErrLastMessages — история по курсору не прочиталась (4011). Отказ
	// хранилища на подписке виден клиенту, в отличие от отказа записи при
	// публикации (ADR-0004).
	ErrLastMessages = newError(protocol.CodeCouldNotGetLastMessages, "история сообщений не прочитана")

	// ErrPublicChannelRequired — недоверенный источник не предъявил публичный
	// канал соединения (4012): подставить его в Sender.id нечем (FR-12).
	ErrPublicChannelRequired = newError(protocol.CodePublicChannelIDRequired, "у соединения нет публичного канала")

	// ErrWrongRequestData — тело не разобралось как RequestBatch, в батче нет
	// ни одного Request или в Request не заполнен oneof command (4013): у
	// оригинала все три — один отказ (application.js:318-327, 510-534).
	ErrWrongRequestData = newError(protocol.CodeWrongRequestData, "запрос не содержит команды")

	// ErrBodyNotJSON — тело сообщения недоверенной публикации не одно
	// JSON-значение (4013, ADR-0057). Код тот же, что у неразобранного тела:
	// собственного у отказа нет, таблица кодов принадлежит контракту.
	ErrBodyNotJSON = newError(protocol.CodeWrongRequestData, "тело сообщения не одно JSON-значение")

	// ErrCommandNotAllowed — команда недоступна источнику (4014): FR-09 для
	// недоверенного, плюс registration и serverStats — они недоступны никому
	// (site/content/docs/compatibility/formats.md §7.3, ADR-0064).
	ErrCommandNotAllowed = newError(protocol.CodeCommandNotAllowed, "команда недоступна источнику")

	// ErrTooManyMessages — сообщений в батче больше лимита (4016, FR-34).
	ErrTooManyMessages = newError(protocol.CodeTooManyMessages, "в запросе слишком много сообщений")

	// ErrNoChannels — пустой список получателей или каналов (4017).
	ErrNoChannels = newError(protocol.CodeNoChannelsFound, "в запросе нет ни одного канала")

	// ErrTooManyChannels — каналов в батче больше лимита (4018, FR-34).
	ErrTooManyChannels = newError(protocol.CodeTooManyChannels, "в запросе слишком много каналов")

	// ErrInvalidChannelID — идентификатор канала не 16 байт (4019, FR-11).
	ErrInvalidChannelID = newError(protocol.CodeInvalidChannelID, "идентификатор канала не 16 байт")

	// ErrPrivateChannelNotAllowed — недоверенный адресует приватный канал
	// (4020, FR-10).
	ErrPrivateChannelNotAllowed = newError(
		protocol.CodePrivateChannelNotAllowed,
		"приватный канал недоступен недоверенному источнику",
	)

	// ErrInvalidChannelSignature — подпись публичного получателя не сошлась
	// (4021, FR-10).
	ErrInvalidChannelSignature = newError(protocol.CodeInvalidChannelSignature, "подпись публичного канала не сошлась")

	// ErrEvicted — соединение вытеснено лимитом max_conn_per_channel, пока
	// подписка читала историю (FR-35, ADR-0039): тот же 4029, что и у
	// вытеснения после подписки.
	ErrEvicted = newError(protocol.CodeTooManyConnections, "соединение вытеснено лимитом соединений канала")

	// ErrTooManyRequests — превышена частота запросов источника (FR-36,
	// ADR-0018). Код тот же 4029 → HTTP 429, что и у max_conn_per_channel:
	// собственного кода у ограничителя нет, потому что таблица 4001 и
	// 4010–4036 принадлежит внешнему контракту и новых значений не
	// приобретает (site/content/docs/configuration/params.md, site/content/docs/compatibility/errors.md §9.1).
	ErrTooManyRequests = newError(protocol.CodeTooManyConnections, "превышена частота запросов")
)

// codedError — ошибка ядра с прикладным кодом. Значения сравниваются по
// указателю, поэтому errors.Is работает по идентичности sentinel-значения, а
// errors.As — по интерфейсу protocol.Coded сквозь обёртки fmt.Errorf("%w").
type codedError struct {
	code   protocol.Code
	reason string
}

func newError(code protocol.Code, reason string) *codedError {
	return &codedError{code: code, reason: reason}
}

func (e *codedError) Error() string { return e.reason }

func (e *codedError) Code() protocol.Code { return e.code }
