package transport

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// restTarget — путь недоверенного маршрута команд. CHANNEL_ID здесь, в отличие
// от /pub/, представляет само соединение: из его публичной части процесс берёт
// Sender.id (FR-12, site/content/docs/compatibility/requests.md §4.3).
func restTarget(channelID string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/rest/?CHANNEL_ID=" + channelID}, query...), "&")
}

// postProto — запрос с телом-кадром protobuf и Content-Type:
// application/octet-stream, который не выбирает режим ни на одном маршруте
// (FR-21).
func postProto(t *testing.T, target string, batch *pb.RequestBatch) *http.Request {
	t.Helper()
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч запроса обязан кодироваться")

	r := post(t, target, string(raw))
	r.Header.Set("Content-Type", "application/octet-stream")
	return r
}

// signPublic — подпись публичного канала-получателя, схема №3: HMAC от
// «public:» и hex-записи канала, сырыми байтами (site/content/docs/compatibility/requests.md §3.3).
func signPublic(t *testing.T, hexID string) []byte {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte("public:" + hexID))
	return mac.Sum(nil)
}

func incomingBatch(msgs ...*pb.IncomingMessage) *pb.RequestBatch {
	return &pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_IncomingMessages{
			IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs},
		},
	}}}
}

func statsBatch(ids ...*pb.ChannelId) *pb.RequestBatch {
	return &pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{Channels: ids}},
	}}}
}

func serverStatsBatch() *pb.RequestBatch {
	return &pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_ServerStats{ServerStats: &pb.ServerStatsRequest{}},
	}}}
}

func publicReceiver(t *testing.T, hexID string) *pb.Receiver {
	t.Helper()
	return &pb.Receiver{Id: idBytes(t, hexID), Signature: signPublic(t, hexID)}
}

func privateReceiver(t *testing.T, hexID string) *pb.Receiver {
	t.Helper()
	return &pb.Receiver{Id: idBytes(t, hexID), IsPrivate: true}
}

func outgoing(body string, expiry uint32, rcpt ...*pb.Receiver) *pb.IncomingMessage {
	return &pb.IncomingMessage{Receivers: rcpt, Body: body, Expiry: expiry}
}

// --- /rest/: формат ---

// Ответ /rest/ бинарен при любом query: оригинал выставляет binaryMode
// принудительно (site/content/docs/compatibility/routes.md §1.1, site/content/docs/compatibility/requests.md §2.1).
func TestRestIsBinaryRegardlessOfQuery(t *testing.T) {
	for _, query := range []string{"", "binaryMode=false", "binaryMode=True"} {
		t.Run("query="+query, func(t *testing.T) {
			h := newFullHarness(t)

			target := restTarget(channelPair(t, chanPrivate, chanPublic))
			if query != "" {
				target += "&" + query
			}
			resp := h.do(
				postProto(t, target, statsBatch(&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)})),
			)

			require.Equalf(t, http.StatusOK, resp.StatusCode, "запрос статистики каналов обязан обслуживаться")
			assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
				"ответ /rest/ бинарен при query %q", query)
			require.Lenf(t, batchOf(t, resp).GetResponses(), 1, "на команду статистики обязан прийти один ответ")
		})
	}
}

// Ответ статистики сохраняет порядок запрошенных каналов и признак приватности
// (site/content/docs/compatibility/formats.md §7.2).
func TestRestAnswersChannelStatsInRequestedOrder(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), statsBatch(
		&pb.ChannelId{Id: idBytes(t, chanPublic), Signature: signPublic(t, chanPublic)},
		&pb.ChannelId{Id: idBytes(t, chanOther), Signature: signPublic(t, chanOther)},
	)))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "запрос статистики обязан обслуживаться")
	stats := batchOf(t, resp).GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 2, "ответ обязан описать оба запрошенных канала")
	assert.Equalf(t, idBytes(t, chanPublic), stats[0].GetId(), "порядок каналов ответа повторяет порядок запроса")
	assert.Equalf(t, idBytes(t, chanOther), stats[1].GetId(), "порядок каналов ответа повторяет порядок запроса")
	assert.Falsef(t, stats[0].GetIsPrivate(), "признак приватности возвращается тем же, каким пришёл")
}

// --- /rest/: модель доверия ---

// Публикация недоверенного источника доходит до подписчика публичного канала,
// и отправитель в ней — CLIENT с публичным каналом соединения, что бы источник
// ни написал в запросе (FR-12).
func TestRestStampsClientSenderIgnoringRequest(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic), "binaryMode=true")

	msg := outgoing(`{"n":1}`, 3600, publicReceiver(t, chanPublic))
	msg.Sender = &pb.Sender{Type: pb.SenderType_BACKEND, Id: idBytes(t, chanOther)}
	resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), incomingBatch(msg)))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация недоверенного источника обязана приниматься")
	require.NoError(t, resp.Body.Close())

	msgs := messagesOf(t, batchOf(t, <-done))
	require.Lenf(t, msgs, 1, "подписчик публичного канала обязан получить сообщение")
	assert.Equalf(t, `{"n":1}`, msgs[0].GetBody(), "тело сообщения доходит как есть")
	assert.Equalf(t, pb.SenderType_CLIENT, msgs[0].GetSender().GetType(),
		"отправителем недоверенного источника сервер ставит CLIENT")
	assert.Equalf(t, idBytes(t, chanPublic), msgs[0].GetSender().GetId(),
		"в Sender.id уходит публичный канал соединения, а не значение из запроса")
}

// Недоверенному источнику доступны только incomingMessages и channelStats, он
// не может адресовать приватный канал и обязан подписать каждый публичный
// (FR-09, FR-10). Отказ уходит текстом даже на бинарном маршруте
// (site/content/docs/compatibility/errors.md §5.1).
func TestRestAppliesTrustModel(t *testing.T) {
	tests := map[string]struct {
		batch *pb.RequestBatch
		want  protocol.Code
	}{
		"статистика процессов": {batch: serverStatsBatch(), want: protocol.CodeCommandNotAllowed},
		"регистрация": {batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_Registration{Registration: &pb.RegisterRequest{}},
		}}}, want: protocol.CodeCommandNotAllowed},
		"приватный получатель": {
			batch: incomingBatch(outgoing(`{"n":1}`, 60, privateReceiver(t, chanPrivate))),
			want:  protocol.CodePrivateChannelNotAllowed,
		},
		"публичный получатель без подписи": {
			batch: incomingBatch(outgoing(`{"n":1}`, 60, &pb.Receiver{Id: idBytes(t, chanPublic)})),
			want:  protocol.CodeInvalidChannelSignature,
		},
		"приватный канал в статистике": {
			batch: statsBatch(&pb.ChannelId{Id: idBytes(t, chanPrivate), IsPrivate: true}),
			want:  protocol.CodePrivateChannelNotAllowed,
		},
		"пустой список получателей": {
			batch: incomingBatch(outgoing(`{"n":1}`, 60)),
			want:  protocol.CodeNoChannelsFound,
		},
		// Подписанный первым получатель не открывает путь следующим: модель
		// доверия проверяет каждого. Тест убивает мутанта
		// S02-untrusted-sig-first-only-transport.
		"неподписанный получатель после подписанного": {
			batch: incomingBatch(
				outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic), &pb.Receiver{Id: idBytes(t, chanOther)}),
			),
			want: protocol.CodeInvalidChannelSignature,
		},
		"приватный получатель после подписанного": {
			batch: incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic), privateReceiver(t, chanPrivate))),
			want:  protocol.CodePrivateChannelNotAllowed,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)

			resp := h.do(postProto(t, restTarget(channelPair(t, chanPrivate, chanPublic)), tt.batch))

			assert.Equalf(t, tt.want.HTTPStatus(), resp.StatusCode, "отказ %d отвечает своим HTTP-статусом", tt.want)
			assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
				"отказ уходит текстом даже на бинарном маршруте (site/content/docs/compatibility/errors.md §5.1)")
			assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит на каждом ответе")
			assert.Equalf(t, tt.want.StatusText(), body(t, resp), "тело отказа — «<код>: <текст>» дословно")
		})
	}
}

// Без публичного канала соединения недоверенный источник получает 4012:
// подставить в Sender.id нечего. К тому же отказу ведут все ошибки CHANNEL_ID
// (параметра нет, подпись не сошлась, значение не по грамматике): публичного
// канала не остаётся (site/content/docs/compatibility/requests.md §3.5).
func TestRestRequiresPublicChannelOfConnection(t *testing.T) {
	tests := map[string]string{
		"параметра нет":             "",
		"только приватная часть":    channelID(t, chanPrivate),
		"пара без подписи":          chanPrivate + ":" + chanPublic,
		"пара с чужой подписью":     chanPrivate + ":" + chanPublic + "." + signPrivate(t, chanPrivate),
		"значение не по грамматике": "garbage",
		"сломан второй элемент":     channelPair(t, chanPrivate, chanPublic) + "/garbage",
	}

	for name, id := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)

			resp := h.do(postProto(t, restTarget(id),
				incomingBatch(outgoing(`{"n":1}`, 60, publicReceiver(t, chanPublic)))))

			assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "отказ 4012 отвечает статусом 400")
			assert.Equalf(t, protocol.CodePublicChannelIDRequired.StatusText(), body(t, resp),
				"у соединения без публичного канала отказ ровно один — 4012")
			_, ok := h.logs.find("публичный канал соединения не определён")
			assert.Truef(t, ok, "причина отказа обязана быть видна в логе, лог: %v", h.logs.all())
		})
	}
}

// Публичный канал соединения проверяется до гейта команд: у оригинала проверка
// стоит до разбора запроса (application.js:306-315, site/content/docs/compatibility/errors.md §5.2).
func TestRestPublicChannelCheckOutranksCommandGate(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(postProto(t, restTarget(""), serverStatsBatch()))

	assert.Equalf(t, protocol.CodePublicChannelIDRequired.StatusText(), body(t, resp),
		"4012 отвечает раньше 4014: отсутствие публичного канала проверяется до команды")
}

// Тело, не разбираемое как RequestBatch, даёт 4013.
func TestRestRejectsUndecodableBody(t *testing.T) {
	h := newFullHarness(t)

	r := post(t, restTarget(channelPair(t, chanPrivate, chanPublic)), "\x08\xff\xff\xff")
	r.Header.Set("Content-Type", "application/octet-stream")
	resp := h.do(r)

	assert.Equalf(t, protocol.CodeWrongRequestData.StatusText(), body(t, resp),
		"неразбираемое тело даёт 4013")
}

// Пустое тело — пустой RequestBatch (DecodeFrame), и батч без единой команды
// отвечает 4013, как у оригинала.
func TestRestRejectsEmptyBody(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(post(t, restTarget(channelPair(t, chanPrivate, chanPublic)), ""))

	assert.Equalf(t, protocol.CodeWrongRequestData.StatusText(), body(t, resp),
		"батч без единой команды даёт 4013")
}

// Тело сверх предела отбраковывается до ядра (FR-20). Доказательство — пустая
// история канала: дойди запрос до публикации, запись бы осталась.
func TestRestRejectsOversizedBody(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = 64 })

	r := post(t, restTarget(channelPair(t, chanPrivate, chanPublic)), strings.Repeat("x", 65))
	resp := h.do(r)
	require.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "тело сверх предела даёт 413")
	require.NoError(t, resp.Body.Close())

	last, err := h.core.LastID(
		t.Context(),
		h.tenantOf(t, "", ""),
		[]channel.Ref{{Public: mustID(t, chanPublic), HasPublic: true}},
	)
	require.NoErrorf(t, err, "последний идентификатор канала обязан читаться")
	assert.Truef(t, last.IsZero(), "отклонённый по размеру запрос не должен доходить до публикации")
}
