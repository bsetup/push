package protocol

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Унаследованный диапазон кодов оригинала. Тест обязан пройти по нему целиком,
// не выбирая удобные значения: критерий готовности шага 3 требует проверить
// текст и HTTP-статус для каждого кода 4010–4036.
const (
	firstInheritedCode = 4010
	lastInheritedCode  = 4036
)

// Таблица — копия docs/compatibility.md §5.2, набранная здесь заново и
// независимо от реализации: тест сверяет две записи одного контракта, а не
// реализацию с самой собой. Пустой текст означает код, не определённый в
// оригинале (4023, 4027, 4028) — дыры в нумерации, а не скрытые коды.
var inheritedCodes = map[Code]string{
	4010: "Wrong Channel Id.",
	4011: "Couldn't get last messages.",
	4012: "Public Channel Id is Required.",
	4013: "Wrong Request Data.",
	4014: "Request command is not allowed.",
	4015: "Wrong Request Command.",
	4016: "Request exceeded the maximum number of messages.",
	4017: "No channels found.",
	4018: "Request exceeded the maximum number of channels.",
	4019: "Request has an invalid channel id.",
	4020: "Private channel is not allowed.",
	4021: "Channel has an invalid signature.",
	4022: "Empty request.",
	4023: "",
	4024: "A verification query is required.",
	4025: "Client Id is required.",
	4026: "Wrong request signature.",
	4027: "",
	4028: "",
	4029: "Too many connections",
	4030: "Wrong ChannelStats Request.",
	4031: "Wrong ServerStats Request.",
	4032: "Bad JSON request.",
	4033: "JSON object doesn't have 'method' property.",
	4034: "JSON object doesn't have 'params' property.",
	4035: "Unknown command.",
	4036: "Wrong Client Id.",
}

// Именованные константы обязаны иметь ровно те числа, которые видит клиент:
// число уходит и HTTP-статусом, и кодом закрытия WebSocket, и в тело ответа.
func TestCodeConstantsHaveInheritedNumbers(t *testing.T) {
	named := map[Code]string{
		CodeWrongChannelID:            "CodeWrongChannelID",
		CodeCouldNotGetLastMessages:   "CodeCouldNotGetLastMessages",
		CodePublicChannelIDRequired:   "CodePublicChannelIDRequired",
		CodeWrongRequestData:          "CodeWrongRequestData",
		CodeCommandNotAllowed:         "CodeCommandNotAllowed",
		CodeWrongRequestCommand:       "CodeWrongRequestCommand",
		CodeTooManyMessages:           "CodeTooManyMessages",
		CodeNoChannelsFound:           "CodeNoChannelsFound",
		CodeTooManyChannels:           "CodeTooManyChannels",
		CodeInvalidChannelID:          "CodeInvalidChannelID",
		CodePrivateChannelNotAllowed:  "CodePrivateChannelNotAllowed",
		CodeInvalidChannelSignature:   "CodeInvalidChannelSignature",
		CodeEmptyRequest:              "CodeEmptyRequest",
		CodeVerificationQueryRequired: "CodeVerificationQueryRequired",
		CodeClientIDRequired:          "CodeClientIDRequired",
		CodeWrongRequestSignature:     "CodeWrongRequestSignature",
		CodeTooManyConnections:        "CodeTooManyConnections",
		CodeWrongChannelStatsRequest:  "CodeWrongChannelStatsRequest",
		CodeWrongServerStatsRequest:   "CodeWrongServerStatsRequest",
		CodeBadJSONRequest:            "CodeBadJSONRequest",
		CodeNoMethodProperty:          "CodeNoMethodProperty",
		CodeNoParamsProperty:          "CodeNoParamsProperty",
		CodeUnknownCommand:            "CodeUnknownCommand",
		CodeWrongClientID:             "CodeWrongClientID",
	}

	assert.Lenf(t, named, 24,
		"в диапазоне 4010–4036 определены 24 кода: 27 значений минус дыры 4023, 4027, 4028")

	for code, name := range named {
		assert.NotEmptyf(t, inheritedCodes[code],
			"константа %s имеет число %d, для которого таблица §5.2 не даёт текста", name, int(code))
	}
}

// Критерий готовности шага 3: для каждого кода диапазона 4010–4036 проверяются
// и текстовое представление, и HTTP-статус по правилу FR-25.
func TestInheritedRangeTextAndHTTPStatus(t *testing.T) {
	for n := firstInheritedCode; n <= lastInheritedCode; n++ {
		code := Code(n)
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			want, listed := inheritedCodes[code]
			require.Truef(t, listed, "код %d обязан присутствовать в таблице §5.2 хотя бы дырой", n)

			assert.Equalf(t, want, code.Text(),
				"текст кода %d обязан совпадать с таблицей §5.2 дословно", n)

			wantStatus := http.StatusBadRequest
			if code == CodeTooManyConnections {
				wantStatus = http.StatusTooManyRequests
			}
			assert.Equalf(t, wantStatus, code.HTTPStatus(),
				"код %d обязан отображаться в HTTP-статус %d по правилу FR-25", n, wantStatus)

			assert.Equalf(t, n, code.CloseCode(),
				"прикладной код %d уходит кодом закрытия WebSocket как есть (FR-18)", n)
		})
	}
}

// Тело ответа и причина закрытия — "<код>: <текст>". Точку сервер не
// дописывает: она входит в текст конкретного кода и есть не у всех (FR-25).
// Вектор 4010 снят со стенда байт-в-байт (smoke.py), 4029 — из теста оригинала
// на переполнение лимита соединений.
func TestStatusTextIsCodeColonSpaceTextWithoutAddedPeriod(t *testing.T) {
	assert.Equalf(t, "4010: Wrong Channel Id.", CodeWrongChannelID.StatusText(),
		"эталон стенда: тело ответа на неверный CHANNEL_ID")
	assert.Equalf(t, "4029: Too many connections", CodeTooManyConnections.StatusText(),
		"у 4029 точки нет — сервер её не дописывает")

	for n := firstInheritedCode; n <= lastInheritedCode; n++ {
		code := Code(n)
		text := inheritedCodes[code]
		if text == "" {
			assert.Emptyf(t, code.StatusText(),
				"код %d не определён в оригинале: текста нет, тело пустое", n)
			continue
		}
		assert.Equalf(t, fmt.Sprintf("%d: %s", n, text), code.StatusText(),
			"тело ответа кода %d собирается как «<код>: <текст>» без правок текста", n)
	}
}

// Правило отображения в HTTP-статус воспроизводит getHttpStatus оригинала
// дословно: меньше 1000 — как есть, 4000 → 200, 4029 → 429, прочее → 400.
func TestHTTPStatusMapping(t *testing.T) {
	tests := []struct {
		name string
		code Code
		want int
	}{
		{name: "обычный HTTP-статус проходит как есть", code: 200, want: 200},
		{name: "404 проходит как есть", code: 404, want: 404},
		{name: "413 транспортного отказа проходит как есть", code: 413, want: 413},
		{name: "999 — последнее значение правила «как есть»", code: 999, want: 999},
		{name: "4000 — единственный код с успешным статусом", code: 4000, want: 200},
		{name: "4029 — единственный код со статусом 429", code: 4029, want: 429},
		{name: "первый унаследованный код", code: 4010, want: 400},
		{name: "последний унаследованный код", code: 4036, want: 400},
		{name: "дыра в нумерации всё равно отображается", code: 4023, want: 400},
		{name: "код вне унаследованного диапазона", code: 4001, want: 400},
		{name: "1000 — первое значение вне правила «как есть»", code: 1000, want: 400},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.code.HTTPStatus(),
				"код %d обязан отображаться в HTTP-статус %d", int(tt.code), tt.want)
		})
	}
}

// FR-18: коды закрытия ниже 1000 поднимаются до 1000, прикладные 4xxx уходят
// клиенту как есть — в отличие от HTTP, где тот же код проходит через таблицу.
func TestCloseCodeRaisesValuesBelowThousand(t *testing.T) {
	tests := []struct {
		name string
		code Code
		want int
	}{
		{name: "ноль поднимается до 1000", code: 0, want: 1000},
		{name: "HTTP-подобный код поднимается до 1000", code: 400, want: 1000},
		{name: "999 поднимается до 1000", code: 999, want: 1000},
		{name: "1000 остаётся собой", code: 1000, want: 1000},
		{name: "прикладной 4010 уходит как есть", code: 4010, want: 4010},
		{name: "прикладной 4029 уходит как есть, не 429", code: 4029, want: 4029},
		{name: "прикладной 4036 уходит как есть", code: 4036, want: 4036},
		{name: "собственный 4001 уходит как есть", code: 4001, want: 4001},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.code.CloseCode(),
				"код закрытия WebSocket для %d обязан быть %d", int(tt.code), tt.want)
		})
	}
}

// ADR-0011: код отклонения протокола v5 намеренно выбран вне унаследованного
// диапазона, чтобы не столкнуться с 4023/4027/4028, если Bitrix однажды их
// займёт.
func TestProtocolV5CodeIsOutsideInheritedRange(t *testing.T) {
	assert.Equalf(t, CodeProtocolV5NotSupported, Code(4001), "код отклонения протокола v5 — 4001")
	assert.Equalf(t, "Protocol v5 is not supported.", CodeProtocolV5NotSupported.Text(),
		"текст 4001 задан docs/compatibility.md §5.3")
	assert.Equalf(t, "4001: Protocol v5 is not supported.", CodeProtocolV5NotSupported.StatusText(),
		"тело ответа собирается тем же правилом, что у унаследованных кодов")
	assert.Equalf(t, http.StatusBadRequest, CodeProtocolV5NotSupported.HTTPStatus(),
		"4001 отображается в 400 общим правилом")

	outside := int(CodeProtocolV5NotSupported) < firstInheritedCode || int(CodeProtocolV5NotSupported) > lastInheritedCode
	assert.Truef(t, outside,
		"4001 обязан лежать вне диапазона 4010–4036, унаследованного от оригинала (ADR-0011)")
	_, listed := inheritedCodes[CodeProtocolV5NotSupported]
	assert.Falsef(t, listed, "собственный код не должен занимать номер из таблицы оригинала")
}
