package transport

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// online подписывает соединение на канал: метку присутствия ставит сама
// подписка (FR-39), и другого способа завести её у транспорта нет.
func (h *harness) online(t *testing.T, refs ...channel.Ref) {
	t.Helper()
	sub, err := h.core.Subscribe(t.Context(), push.SubscribeRequest{Tenant: h.tenantOf(t, "", ""), Refs: refs})
	require.NoErrorf(t, err, "подписка обязана проходить")
	t.Cleanup(func() { h.core.Unsubscribe(sub.Conn) })
}

// GET /pub/ отдаёт присутствие каналов: только приватные и только онлайн,
// Content-Type text/plain (FR-52, docs/compatibility.md §1.4). Подписи здесь
// нет вовсе — маршрут доверенный (§3.5).
func TestChannelStatsAnswersOnlinePrivateChannels(t *testing.T) {
	h := newFullHarness(t)
	h.online(t, privateRef(t, chanPrivate))

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"/"+chanOther))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "статистика каналов обязана отдаваться успехом")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"Content-Type у GET /pub/ — text/plain, несмотря на JSON в теле (§1.4)")
	assert.Equalf(t, `{"infos":[{"channel":"`+chanPrivate+`","subscribers":1}]}`, body(t, resp),
		"офлайн-канал обязан исчезать из массива, а не приходить с признаком «не в сети»")
}

// Маршрут доверенный: подпись приватного канала на нём не проверяется вовсе,
// даже присланная и заведомо неверная (docs/compatibility.md §3.5).
func TestChannelStatsIgnoresPrivateSignature(t *testing.T) {
	h := newFullHarness(t)
	h.online(t, privateRef(t, chanPrivate))

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"."+strings.Repeat("0", 32)))

	assert.Equalf(t, `{"infos":[{"channel":"`+chanPrivate+`","subscribers":1}]}`, body(t, resp),
		"неверная подпись на доверенном маршруте не проверяется и ответ не меняет")
}

// Спрашивается только приватная часть канала: пара private:public даёт один
// ChannelId с isPrivate = true, а не два (routing.js:149-155). Видно это лишь в
// кадре: текстовый конвертер публичную часть всё равно отфильтровал бы, и
// лишний вопрос про неё остался бы незамеченным.
func TestChannelStatsAsksAboutPrivatePartOnly(t *testing.T) {
	h := newFullHarness(t)
	h.online(t, channel.Ref{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true})
	target := "/bitrix/pub/?CHANNEL_ID=" + channelPair(t, chanPrivate, chanPublic)

	frame := h.do(get(t, target+"&binaryMode=true"))

	channels := batchOf(t, frame).GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, channels, 1, "пара private:public обязана давать один вопрос, а не два")
	assert.Equalf(t, idBytes(t, chanPrivate), channels[0].GetId(), "спрашивается приватная часть канала")
	assert.Truef(t, channels[0].GetIsPrivate(), "вопрос обязан идти в приватное пространство меток")

	assert.Equalf(t, `{"infos":[{"channel":"`+chanPrivate+`","subscribers":1}]}`, body(t, h.do(get(t, target))),
		"в текстовом ответе обязана быть одна запись — приватная часть канала")
}

// Пустой CHANNEL_ID даёт 4017, а не 4010: у оригинала неразобранный список
// схлопывается в пустой (connection.js:82-115), а отказывает уже проверка
// «каналов нет вовсе» (application.js:542-551).
func TestChannelStatsEmptyChannelIDAnswers4017(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "запрос без каналов обязан отклоняться")
	assert.Equalf(t, "4017: No channels found.", body(t, resp),
		"пустой список каналов на GET /pub/ — это 4017, а не 4010")
}

// Неразобранный CHANNEL_ID — тот же 4017 по той же причине, и о самой беде
// разбора остаётся запись в журнале (NFR-13).
func TestChannelStatsUnparsableChannelIDAnswers4017AndLogs(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID=zzz"))

	assert.Equalf(t, "4017: No channels found.", body(t, resp),
		"список, не прошедший грамматику, отбрасывается целиком и даёт 4017")
	_, found := h.logs.find("список каналов не разобран, статистика соберётся по пустому списку")
	assert.Truef(t, found, "беда разбора обязана оставлять запись в журнале")
}

// Лимит каналов на список действует и здесь: 101 канал даёт 4018
// (FR-34, ADR-0032).
func TestChannelStatsOverChannelLimitAnswers4018(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxChannelsPerRequest = 2 })

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"/"+chanPublic+"/"+chanOther))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "превышение лимита каналов обязано отклоняться")
	assert.Equalf(t, "4018: Request exceeded the maximum number of channels.", body(t, resp),
		"лимит каналов считается по списку CHANNEL_ID целиком")
}

// Форму ответа выбирает режим соединения: в binaryMode это кадр
// ResponseBatch, и офлайн-каналы из него не выпадают — фильтрует их текстовый
// конвертер, а не сама команда (httprequest.js:35-50, §7.2).
func TestChannelStatsInBinaryModeAnswersFrameWithOfflineToo(t *testing.T) {
	h := newFullHarness(t)
	h.online(t, privateRef(t, chanPrivate))

	resp := h.do(get(t, "/bitrix/pub/?binaryMode=true&CHANNEL_ID="+chanPrivate+"/"+chanOther))

	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"в binaryMode тело — кадр protobuf (FR-21)")
	batch := batchOf(t, resp)
	require.Lenf(t, batch.GetResponses(), 1, "статистика каналов уходит одним Response в батче")

	channels := batch.GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, channels, 2, "в кадре обязаны быть оба запрошенных канала, включая офлайн")
	assert.Truef(t, channels[0].GetIsOnline(), "первый канал онлайн")
	assert.Falsef(t, channels[1].GetIsOnline(), "второй канал офлайн")
	assert.Truef(t, channels[0].GetIsPrivate(), "спрашивается приватная часть канала")
}
