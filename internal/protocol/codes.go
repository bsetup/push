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
// WebSocket, и текстом внутри тела ответа (site/content/docs/compatibility/errors.md §5.1).
type Code int

// Коды, унаследованные от оригинала (site/content/docs/compatibility/errors.md §5.2). Номера 4023,
// 4027 и 4028 оригинал не определяет, и собственный код их не занимает
// (CodeProtocolV5NotSupported).
//
// Часть кодов недостижима: 4022, 4024 и 4032–4035 у оригинала обслуживают
// маршруты /register-client/ и /systemctl/, которых у нас нет
// (site/content/docs/compatibility/routes.md §1.3), а 4015, 4030 и 4031 не возникают (почему —
// site/content/docs/compatibility/errors.md §5.2). Они объявлены, потому что таблица кодов —
// справочник контракта целиком, а не список возвращаемого. 4026 у оригинала
// отвечает на /systemctl/ и в cloudMode, у нас — отказ защиты публикации на
// /pub/: publish_auth арендатора (ADR-0075) и подпись облачного режима
// (ADR-0076).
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

// CodeProtocolV5NotSupported — единственный собственный код bsetup-pushd. Он
// вне унаследованного диапазона 4010–4036: номер внутри него может занять
// будущая ревизия протокола Bitrix (ADR-0011).
const CodeProtocolV5NotSupported Code = 4001

// codeSuccess — единственный код оригинала с успешным HTTP-статусом. Текста
// и производителя у него нет; он объявлен, потому что таблица getHttpStatus
// оригинала воспроизводится целиком, с этой веткой (site/content/docs/compatibility/errors.md
// §5.1).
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

// errorCodes — таблица «ошибка → код» для sentinel-ошибок пакетов, которые
// этот пакет импортирует (docs/development/style.md §4): ошибки объявлены там, где
// рождаются, и о кодах не знают. Ошибки push свой код несут сами (Coded).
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

// Coded — ошибка, знающая собственный код. Нужна пакетам, которых errorCodes
// назвать не может: internal/push импортирует этот пакет ради MessageID и pb,
// и ссылка отсюда на его ошибки замкнула бы цикл импорта. Отображение и для
// них остаётся в CodeOf.
type Coded interface {
	error
	Code() Code
}

// CodeOf — прикладной код ошибки: по Coded, иначе по errorCodes, сквозь
// обёртки %w. Транспорт спрашивает код только у неё (NFR-12, см. failCode).
// Второе значение отличает «кода нет» от кода 0.
//
// Образец обёртки с причиной — fmt.Errorf("%w: …: %v", Sentinel, cause):
// через %w идёт только сентинел, причина — текстом. Так код выбирается по
// сентинелу, а не по Coded или сентинелу из цепочки причины, и цепочка
// драйвера наружу не выходит.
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
