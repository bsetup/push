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
// Content-Type text/plain (FR-52, site/content/docs/compatibility/routes.md §1.4). Подпись канала
// не нужна: маршрут доверенный (§3.5).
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

// Подпись приватного канала на доверенном /pub/ не проверяется, даже
// присланная и неверная (site/content/docs/compatibility/requests.md §3.5).
func TestChannelStatsIgnoresPrivateSignature(t *testing.T) {
	h := newFullHarness(t)
	h.online(t, privateRef(t, chanPrivate))

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"."+strings.Repeat("0", 32)))

	assert.Equalf(t, `{"infos":[{"channel":"`+chanPrivate+`","subscribers":1}]}`, body(t, resp),
		"неверная подпись на доверенном маршруте не проверяется и ответ не меняет")
}

// Пара private:public даёт один ChannelId с isPrivate = true (statsChannels,
// routing.js:149-155). Проверка идёт по кадру: текстовый ответ публичную часть
// отфильтровал бы, и лишний вопрос про неё остался бы незамеченным.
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

// Пустой CHANNEL_ID на GET /pub/ даёт 4017, а не 4010 подписки
// (statsChannels, application.js:542-551).
func TestChannelStatsEmptyChannelIDAnswers4017(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "запрос без каналов обязан отклоняться")
	assert.Equalf(t, "4017: No channels found.", body(t, resp),
		"пустой список каналов на GET /pub/ — это 4017, а не 4010")
}

// Неразобранный CHANNEL_ID тоже даёт 4017 и оставляет запись в журнале
// (NFR-13, statsChannels).
func TestChannelStatsUnparsableChannelIDAnswers4017AndLogs(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID=zzz"))

	assert.Equalf(t, "4017: No channels found.", body(t, resp),
		"список, не прошедший грамматику, отбрасывается целиком и даёт 4017")
	_, found := h.logs.find("список каналов не разобран, статистика соберётся по пустому списку")
	assert.Truef(t, found, "беда разбора обязана оставлять запись в журнале")
}

// Список длиннее limits.max_channels_per_request даёт 4018 и на GET /pub/
// (FR-34, ADR-0032).
func TestChannelStatsOverChannelLimitAnswers4018(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxChannelsPerRequest = 2 })

	resp := h.do(get(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"/"+chanPublic+"/"+chanOther))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "превышение лимита каналов обязано отклоняться")
	assert.Equalf(t, "4018: Request exceeded the maximum number of channels.", body(t, resp),
		"лимит каналов считается по списку CHANNEL_ID целиком")
}

// В binaryMode GET /pub/ отвечает кадром ResponseBatch, и офлайн-каналы в нём
// остаются: отфильтровывает их только текстовый ответ (httprequest.js:35-50,
// site/content/docs/compatibility/formats.md §7.2).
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
