package protocol

import (
	"errors"
	"net/http"
	"strconv"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/tenant"
)

// Code — прикладной код протокола. Одно и то же число видно клиенту тремя
// разными способами: через таблицу — HTTP-статусом, как есть — кодом закрытия
// WebSocket, и текстом внутри тела ответа (docs/compatibility.md §5.1).
type Code int

// Коды, унаследованные от оригинала (docs/compatibility.md §5.2). Номера 4023,
// 4027 и 4028 в оригинале не определены — это дыры в нумерации, и собственные
// коды их не занимают намеренно (ADR-0011).
//
// Часть кодов недостижима в текущей версии: 4022, 4024 и 4032–4035
// обслуживали маршруты /register-client/ и /systemctl/, которых у нас нет
// (docs/compatibility.md §1.3). Они объявлены, потому что таблица кодов — это
// справочник контракта целиком, а не список того, что сегодня возвращается.
// 4026 у оригинала отвечал на /systemctl/ и в cloudMode, у нас — отказ защиты
// публикации арендатора на /pub/ (ADR-0075).
const (
	CodeWrongChannelID            Code = 4010
	CodeCouldNotGetLastMessages   Code = 4011
	CodePublicChannelIDRequired   Code = 4012
	CodeWrongRequestData          Code = 4013
	CodeCommandNotAllowed         Code = 4014
	CodeWrongRequestCommand       Code = 4015
	CodeTooManyMessages           Code = 4016
	CodeNoChannelsFound           Code = 4017
	CodeTooManyChannels           Code = 4018
	CodeInvalidChannelID          Code = 4019
	CodePrivateChannelNotAllowed  Code = 4020
	CodeInvalidChannelSignature   Code = 4021
	CodeEmptyRequest              Code = 4022
	CodeVerificationQueryRequired Code = 4024
	CodeClientIDRequired          Code = 4025
	CodeWrongRequestSignature     Code = 4026
	CodeTooManyConnections        Code = 4029
	CodeWrongChannelStatsRequest  Code = 4030
	CodeWrongServerStatsRequest   Code = 4031
	CodeBadJSONRequest            Code = 4032
	CodeNoMethodProperty          Code = 4033
	CodeNoParamsProperty          Code = 4034
	CodeUnknownCommand            Code = 4035
	CodeWrongClientID             Code = 4036
)

// CodeProtocolV5NotSupported — единственный собственный код `bsetup-pushd`.
// Выбран вне унаследованного диапазона 4010–4036, чтобы не столкнуться с
// номером, который будущая ревизия протокола Bitrix может занять
// ([ADR-0011](../../docs/adr/0011-reject-protocol-v5.md)).
const CodeProtocolV5NotSupported Code = 4001

// codeSuccess — единственный код оригинала с успешным HTTP-статусом.
// Собственного текста и производителя у него нет; он существует здесь потому,
// что таблица getHttpStatus оригинала воспроизводится целиком, включая эту
// ветку (docs/compatibility.md §5.1).
const codeSuccess Code = 4000

// codeTexts — тексты кодов дословно, как их видит клиент. Точка входит в текст
// и есть не у всех кодов: у 4029 её нет (FR-25). Ни один текст не собирается
// программно и не переводится — это байты внешнего контракта.
var codeTexts = map[Code]string{
	CodeProtocolV5NotSupported:    "Protocol v5 is not supported.",
	CodeWrongChannelID:            "Wrong Channel Id.",
	CodeCouldNotGetLastMessages:   "Couldn't get last messages.",
	CodePublicChannelIDRequired:   "Public Channel Id is Required.",
	CodeWrongRequestData:          "Wrong Request Data.",
	CodeCommandNotAllowed:         "Request command is not allowed.",
	CodeWrongRequestCommand:       "Wrong Request Command.",
	CodeTooManyMessages:           "Request exceeded the maximum number of messages.",
	CodeNoChannelsFound:           "No channels found.",
	CodeTooManyChannels:           "Request exceeded the maximum number of channels.",
	CodeInvalidChannelID:          "Request has an invalid channel id.",
	CodePrivateChannelNotAllowed:  "Private channel is not allowed.",
	CodeInvalidChannelSignature:   "Channel has an invalid signature.",
	CodeEmptyRequest:              "Empty request.",
	CodeVerificationQueryRequired: "A verification query is required.",
	CodeClientIDRequired:          "Client Id is required.",
	CodeWrongRequestSignature:     "Wrong request signature.",
	CodeTooManyConnections:        "Too many connections",
	CodeWrongChannelStatsRequest:  "Wrong ChannelStats Request.",
	CodeWrongServerStatsRequest:   "Wrong ServerStats Request.",
	CodeBadJSONRequest:            "Bad JSON request.",
	CodeNoMethodProperty:          "JSON object doesn't have 'method' property.",
	CodeNoParamsProperty:          "JSON object doesn't have 'params' property.",
	CodeUnknownCommand:            "Unknown command.",
	CodeWrongClientID:             "Wrong Client Id.",
}

// Text — текст кода как есть. Для номера, не определённого в оригинале,
// возвращает пустую строку.
func (c Code) Text() string { return codeTexts[c] }

// StatusText — то, что уходит телом HTTP-ответа и причиной закрытия
// WebSocket: «<код>: <текст>» в text/plain, даже на маршрутах с protobuf- или
// JSON-ответом (FR-25). Точка не дописывается: она часть текста конкретного
// кода. Код без текста даёт пустое тело — так же, как getStatusText оригинала
// при пустом reason.
func (c Code) StatusText() string {
	text := c.Text()
	if text == "" {
		return ""
	}
	return strconv.Itoa(int(c)) + ": " + text
}

// HTTPStatus воспроизводит таблицу getHttpStatus оригинала дословно: значение
// меньше 1000 — это уже готовый HTTP-статус и проходит как есть; 4000 → 200;
// 4029 → 429; всё остальное → 400 (FR-25).
func (c Code) HTTPStatus() int {
	if c < 1000 {
		return int(c)
	}
	switch c {
	case codeSuccess:
		return http.StatusOK
	case CodeTooManyConnections:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadRequest
	}
}

// CloseCode — код закрытия WebSocket. В отличие от HTTP, прикладной код уходит
// клиенту как есть; поднимаются до 1000 только значения ниже него, недопустимые
// в кадре закрытия (FR-18).
func (c Code) CloseCode() int {
	if c < 1000 {
		return 1000
	}
	return int(c)
}

// errorCodes — единственная таблица отображения «ошибка → код» на весь проект
// (docs/development.md §4). Sentinel-ошибки объявлены там, где рождаются, и о
// кодах не знают; знание о том, каким кодом отвечают на каждую, собрано здесь,
// а не размазано по обработчикам маршрутов.
//
// Порядок значим: первое совпадение по errors.Is выигрывает, поэтому частные
// ошибки обязаны идти раньше общих.
var errorCodes = []struct {
	err  error
	code Code
}{
	{channel.ErrWrongChannelID, CodeWrongChannelID},
	{tenant.ErrTenantRequired, CodeClientIDRequired},
	{tenant.ErrUnknownTenant, CodeWrongClientID},
	{tenant.ErrPublishUnauthorized, CodeWrongRequestSignature},
}

// Coded — ошибка, знающая собственный код. Нужна там, куда таблица errorCodes
// не дотягивается: internal/push импортирует этот пакет ради MessageID и pb,
// поэтому назвать его ошибки здесь означало бы цикл импорта. Код при этом
// по-прежнему объявлен рядом с ошибкой, а отображение остаётся единственной
// точкой — CodeOf (development.md §4).
type Coded interface {
	error
	Code() Code
}

// CodeOf — единственная точка отображения ошибки в прикладной код:
// транспортный слой вызывает её один раз в общей точке выхода обработчика, а
// не повторяет errors.Is по маршрутам (NFR-12). Работает через обёртки
// fmt.Errorf("%w: …"). Второе значение отличает «кода нет» от кода 0.
//
// Образец обёртки с причиной — fmt.Errorf("%w: …: %v", Sentinel, cause):
// оборачивается только сентинел, причина идёт текстом. Так код выбирает
// сентинел, а не Coded или сентинел из цепочки причины, и цепочка драйвера
// наружу не выходит. %v здесь намеренный, а не пропущенный %w.
func CodeOf(err error) (Code, bool) {
	var coded Coded
	if errors.As(err, &coded) {
		return coded.Code(), true
	}
	for _, m := range errorCodes {
		if errors.Is(err, m.err) {
			return m.code, true
		}
	}
	return 0, false
}
