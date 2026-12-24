package transport

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func publishTarget(hexChannel string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/pub/?CHANNEL_ID=" + hexChannel}, query...), "&")
}

func TestPublishAnswers200WithEmptyBody(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(post(t, publishTarget(chanPrivate), `{"module_id":"im"}`))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация подтверждается кодом 200")
	assert.Emptyf(t, body(t, resp), "тело ответа публикации пустое: PHP его не разбирает")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"Content-Type ответа публикации — text/plain (site/content/docs/compatibility/requests.md §2.3)")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"),
		"разрешающий заголовок CORS стоит на каждом ответе")
}

// Ожидание регистрации отличает живую доставку от докачки.
func (h *harness) subscriber(t *testing.T, hexChannel string) <-chan *http.Response {
	t.Helper()
	return h.subscriberRaw(t, channelID(t, hexChannel))
}

func (h *harness) subscriberRaw(t *testing.T, channelID string, query ...string) <-chan *http.Response {
	t.Helper()
	before := h.core.Hub().Channels()
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTargetRaw(channelID, query...))) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > before },
		2*time.Second, time.Millisecond, "подписка обязана попасть в реестр соединений до публикации")
	return done
}

func TestPublishDeliversBodyToSubscriber(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriber(t, chanPrivate)

	resp := h.do(post(t, publishTarget(chanPrivate), `{"module_id":"im","command":"ping"}`))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация обязана приниматься")
	require.NoError(t, resp.Body.Close())

	got := frames(t, <-done)
	require.Lenf(t, got, 1, "тело запроса публикации — ровно одно сообщение")
	assert.Equalf(t, `{"module_id":"im","command":"ping"}`, got[0].Text,
		"тело доходит до подписчика тем же, каким пришло")
}

func TestPublishAddsPublicReceiverOfChannelPair(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic))

	resp := h.do(post(t, publishTarget(channelPair(t, chanPrivate, chanPublic)), `{"n":1}`))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация в пару private:public обязана приниматься")
	require.NoError(t, resp.Body.Close())

	got := frames(t, <-done)
	require.Lenf(t, got, 1, "подписчик публичной части обязан получить сообщение")
	assert.Equalf(t, `{"n":1}`, got[0].Text, "тело доходит до подписчика публичного канала целиком")
}

func (h *harness) catchUp(t *testing.T, hexChannel string, cursor protocol.MessageID) []string {
	t.Helper()
	resp := h.do(get(t, subscribeTarget(t, hexChannel, "mid="+cursor.String())))
	return bodies(frames(t, resp))
}

func TestPublishReadsMessageExpiryHeader(t *testing.T) {
	tests := map[string]struct {
		header string
		want   []string
	}{
		"заголовок задан":         {header: "3600", want: []string{`{"n":1}`}},
		"заголовка нет":           {header: "", want: []string{}},
		"значение не разбирается": {header: "навсегда", want: []string{}},
		"значение не больше нуля": {header: "0", want: []string{}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			anchor := h.publish(t, chanPrivate, `{"n":0}`, 60)

			r := post(t, publishTarget(chanPrivate), `{"n":1}`)
			if tt.header != "" {
				r.Header.Set("Message-Expiry", tt.header)
			}
			// Возврат обработчика означает исполнение группы (ADR-0039).
			require.NoError(t, h.do(r).Body.Close())

			assert.Equalf(t, tt.want, h.catchUp(t, chanPrivate, anchor),
				"докачка обязана показывать ровно то, что попало в хранилище")
		})
	}
}

func TestPublishKeepsBodyUnescaped(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriber(t, chanPrivate)
	const raw = `{"text":"<b>a & b</b> \"в кавычках\"","q":"'"}`

	require.NoError(t, h.do(post(t, publishTarget(chanPrivate), raw)).Body.Close())

	stream := body(t, <-done)
	assert.Containsf(t, stream, raw, "тело обязано лежать в кадре ровно теми же байтами, какими пришло")
	got, err := protocol.DecodeLegacy(stream)
	require.NoErrorf(t, err, "ответ подписки обязан быть легаси-потоком")
	require.Lenf(t, got, 1, "одно сообщение — один кадр")
	assert.Equalf(t, raw, got[0].Text, "поле text не экранируется ни при публикации, ни при отдаче")
}

func TestPublishWarnsOnNonJSONBody(t *testing.T) {
	h := newFullHarness(t)
	anchor := h.publish(t, chanPrivate, `{"n":0}`, 60)

	r := post(t, publishTarget(chanPrivate), "просто строка")
	r.Header.Set("Message-Expiry", "3600")
	require.NoError(t, h.do(r).Body.Close())

	rec, ok := h.logs.find("тело публикации не разбирается как JSON, публикуется как есть")
	require.Truef(t, ok, "невалидный JSON обязан оставлять предупреждение, лог: %v", h.logs.all())
	assert.NotEmptyf(t, rec["request_id"], "запись запроса обязана нести request_id (NFR-15)")
	assert.Equalf(t, []string{"просто строка"}, h.catchUp(t, chanPrivate, anchor),
		"предупреждение не отменяет публикации: сообщение доставляется как есть")
}

func TestPublishStampsBackendSender(t *testing.T) {
	h := newFullHarness(t)
	anchor := h.publish(t, chanPrivate, `{"n":0}`, 60)

	r := post(t, publishTarget(chanPrivate), `{"n":1}`)
	r.Header.Set("Message-Expiry", "3600")
	require.NoError(t, h.do(r).Body.Close())

	sub, err := h.core.Subscribe(t.Context(), push.SubscribeRequest{
		Tenant: h.tenantOf(t, "", ""),
		Refs:   []channel.Ref{{Private: mustID(t, chanPrivate)}},
		Cursor: &anchor,
	})
	require.NoErrorf(t, err, "докачка по курсору обязана проходить")
	defer h.core.Unsubscribe(sub.Conn)

	require.Lenf(t, sub.Backlog, 1, "опубликованное сообщение обязано быть в истории")
	assert.Equalf(t, pb.SenderType_BACKEND, sub.Backlog[0].GetSender().GetType(),
		"публикация с доверенного маршрута помечается отправителем BACKEND")
}

func TestCatchUpConcatenatesFramesWithoutSeparator(t *testing.T) {
	h := newFullHarness(t)
	anchor := h.publish(t, chanPrivate, `{"n":0}`, 60)

	for _, payload := range []string{`{"n":1}`, `{"n":2}`} {
		r := post(t, publishTarget(chanPrivate), payload)
		r.Header.Set("Message-Expiry", "3600")
		require.NoError(t, h.do(r).Body.Close())
	}

	stream := body(t, h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+anchor.String()))))

	got, err := protocol.DecodeLegacy(stream)
	require.NoErrorf(t, err, "ответ докачки обязан быть легаси-потоком")
	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`}, bodies(got), "докачка отдаёт обе публикации одним ответом")
	assert.Containsf(t, stream, protocol.LegacyEnd+protocol.LegacyBegin,
		"между кадрами нет разделителя: конец одного маркера сразу переходит в начало следующего")
}

func TestPublishDeliversToEveryChannelOfList(t *testing.T) {
	h := newFullHarness(t)
	first := h.subscriber(t, chanPrivate)
	second := h.subscriber(t, chanOther)

	resp := h.do(post(t, publishTarget(chanPrivate+"/"+chanOther), `{"n":1}`))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация в список каналов обязана приниматься")
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, []string{`{"n":1}`}, bodies(frames(t, <-first)), "первый канал списка обязан получить сообщение")
	assert.Equalf(t, []string{`{"n":1}`}, bodies(frames(t, <-second)), "второй канал списка обязан получить сообщение")
}

func TestPublishSurvivesCancelledRequestContext(t *testing.T) {
	h := newFullHarness(t)
	anchor := h.publish(t, chanPrivate, `{"n":0}`, 60)

	ctx, cancel := context.WithCancel(t.Context())
	r := post(t, publishTarget(chanPrivate), `{"n":1}`).WithContext(ctx)
	r.Header.Set("Message-Expiry", "3600")
	cancel()

	resp := h.do(r)

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "ушедший клиент не меняет кода ответа")
	require.NoError(t, resp.Body.Close())
	assert.Equalf(t, []string{`{"n":1}`}, h.catchUp(t, chanPrivate, anchor),
		"публикация не должна отменяться вместе с запросом, ответ на который уже отдан")
}

func TestPublishVerifiesOnlyChannelPairSignature(t *testing.T) {
	tests := map[string]struct {
		channelID string
		delivered []string
	}{
		"чужая подпись приватного канала": {
			channelID: chanPrivate + "." + signPrivate(t, chanOther),
			delivered: []string{`{"n":1}`},
		},
		"чужая подпись пары private:public": {
			channelID: chanPrivate + ":" + chanPublic + "." + signPrivate(t, chanPrivate),
			delivered: []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			done := h.subscriber(t, chanPrivate)

			require.NoError(t, h.do(post(t, publishTarget(tt.channelID), `{"n":1}`)).Body.Close())

			assert.Equalf(t, tt.delivered, bodies(frames(t, <-done)),
				"доверенность маршрута снимает только проверку подписи одиночного приватного канала")
		})
	}
}

func TestPublishWithEmptyBodyPublishesNothing(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriber(t, chanPrivate)

	resp := h.do(post(t, publishTarget(chanPrivate), ""))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "пустое тело не меняет кода ответа")
	require.NoError(t, resp.Body.Close())
	_, ok := h.logs.find("публиковать нечего: тело запроса пусто")
	assert.Truef(t, ok, "пустая публикация обязана оставлять запись в логе, лог: %v", h.logs.all())

	assert.Emptyf(t, bodies(frames(t, <-done)), "из пустого тела сообщение не рождается")
}

func TestPublishWithWrongChannelIDLogsFailure(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriber(t, chanPrivate)

	resp := h.do(post(t, "/bitrix/pub/?CHANNEL_ID=garbage", `{"n":1}`))

	assert.Equalf(t, http.StatusOK, resp.StatusCode,
		"ответ ушёл до разбора CHANNEL_ID и отказом стать уже не может")
	require.NoError(t, resp.Body.Close())
	rec, ok := h.logs.find(refusedRecord)
	require.Truef(t, ok, "отказ публикации обязан оставлять запись в логе, лог: %v", h.logs.all())
	assert.NotEmptyf(t, rec["request_id"], "запись запроса обязана нести request_id (NFR-15)")

	assert.Emptyf(t, bodies(frames(t, <-done)), "неразобранный CHANNEL_ID не должен ничего доставлять")
}

func TestPublishRejectsOversizedChunkedBody(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = 64 })
	done := h.subscriber(t, chanPrivate)

	r := post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))
	r.ContentLength = -1
	r.TransferEncoding = []string{"chunked"}

	resp := h.do(r)

	assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode,
		"переполнение MaxBytesReader — транспортный отказ 413, а не 500")
	require.NoError(t, resp.Body.Close())
	assert.Emptyf(t, bodies(frames(t, <-done)), "отклонённое по размеру тело публиковаться не должно")
}

type gatedStore struct {
	push.Store
	allowed   chan struct{}
	release   sync.Once
	committed chan struct{}
}

// allow идемпотентен: cleanup освобождает хранилище и при отказе теста.
func (s *gatedStore) allow() { s.release.Do(func() { close(s.allowed) }) }

func newGatedStore(limits config.Limits) *gatedStore {
	return &gatedStore{
		Store: memory.NewStore(memory.StoreOptions{
			MessageTTL: limits.MessageTTL.Duration(), ChannelTTL: limits.ChannelTTL.Duration(),
		}),
		allowed:   make(chan struct{}),
		committed: make(chan struct{}, 1),
	}
}

func (s *gatedStore) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	<-s.allowed
	ids, err := s.Store.Commit(ctx, tenant, drafts)
	select {
	case s.committed <- struct{}{}:
	default:
	}
	return ids, err
}

func TestPublishAnswersBeforeStoreCommit(t *testing.T) {
	var store *gatedStore
	h := newFullHarness(t, func(o *tuning) {
		store = newGatedStore(o.Limits)
		o.Store = store
		o.Core = newCore(o)
	})
	// Настоящий слушатель проверяет отправку ответа до возврата обработчика.
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)
	t.Cleanup(store.allow)

	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+publishTarget(chanPrivate), strings.NewReader(`{"n":1}`))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")
	r.Header.Set("Message-Expiry", "3600")

	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(r)
	require.NoErrorf(t, err, "ответ обязан прийти, пока хранилище держит выдачу mid (ADR-0004)")

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация подтверждается кодом 200")
	assert.Emptyf(t, body(t, resp), "тело ответа публикации пустое")
	assert.Emptyf(t, store.committed, "к моменту ответа фиксация в хранилище не состоялась")

	store.allow()
	require.Eventuallyf(t, func() bool { return len(store.committed) == 1 },
		2*time.Second, time.Millisecond, "отпущенная публикация обязана дойти до записи")
}

func binaryPublishTarget() string {
	return "/bitrix/pub/?binaryMode=true&hostname=portal.example"
}

func TestBinaryPublishProcessesEveryRequestOfBatch(t *testing.T) {
	h := newFullHarness(t)
	cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)

	resp := h.do(postProto(t, binaryPublishTarget(), &pb.RequestBatch{Requests: []*pb.Request{
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{
				outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)),
				outgoing(`{"n":2}`, 3600, privateReceiver(t, chanPrivate)),
			},
		}}},
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{outgoing(`{"n":3}`, 3600, privateReceiver(t, chanPrivate))},
		}}},
	}}))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "бинарная публикация обязана приниматься")
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}, h.catchUp(t, chanPrivate, cursor),
		"каждое сообщение каждого Request батча обязано дойти до получателя (ADR-0032)")
}

func TestBinaryPublishExpectsNoLengthPrefix(t *testing.T) {
	batch := incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)))
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч обязан кодироваться")

	// Varint длины может быть законным ключом protobuf, поэтому сравниваются оба тела.
	prefixed := append(protowire.AppendVarint(nil, uint64(len(raw))), raw...)

	tests := map[string]struct {
		body string
		want []string
	}{
		"как есть":           {body: string(raw), want: []string{`{"n":1}`}},
		"с length-префиксом": {body: string(prefixed), want: []string{}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)

			r := post(t, binaryPublishTarget(), tt.body)
			r.Header.Set("Content-Type", "application/octet-stream")
			resp := h.do(r)
			require.NoError(t, resp.Body.Close())

			assert.Equalf(t, tt.want, h.catchUp(t, chanPrivate, cursor),
				"тело %q обязано дать %d сообщений", name, len(tt.want))
		})
	}
}

func TestContentTypeDoesNotSelectBinaryMode(t *testing.T) {
	for _, query := range []string{"", "binaryMode=True", "binaryMode=1", "binaryMode=false"} {
		t.Run("query="+query, func(t *testing.T) {
			h := newFullHarness(t)
			done := h.subscriber(t, chanPrivate)

			target := publishTarget(chanPrivate)
			if query != "" {
				target += "&" + query
			}
			r := post(t, target, `{"module_id":"im"}`)
			r.Header.Set("Content-Type", "application/octet-stream")
			resp := h.do(r)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация обязана приниматься")
			require.NoError(t, resp.Body.Close())

			assert.Equalf(t, []string{`{"module_id":"im"}`}, bodies(frames(t, <-done)),
				"при query %q тело обязано уйти подписчику текстом", query)
		})
	}
}

func TestBinaryPublishStampsBackendSender(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriberRaw(t, channelPair(t, chanOther, chanPublic), "binaryMode=true")

	msg := outgoing(`{"n":1}`, 3600, &pb.Receiver{Id: idBytes(t, chanPublic)})
	msg.Sender = &pb.Sender{Type: pb.SenderType_CLIENT, Id: idBytes(t, chanOther)}
	resp := h.do(postProto(t, binaryPublishTarget()+"&CHANNEL_ID="+channelPair(t, chanPrivate, chanPublic),
		incomingBatch(msg)))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "бинарная публикация обязана приниматься")
	require.NoError(t, resp.Body.Close())

	msgs := messagesOf(t, batchOf(t, <-done))
	require.Lenf(t, msgs, 1, "подписчик обязан получить сообщение")
	assert.Equalf(t, pb.SenderType_BACKEND, msgs[0].GetSender().GetType(),
		"отправителем доверенного источника сервер ставит BACKEND")
	assert.Emptyf(t, msgs[0].GetSender().GetId(),
		"у BACKEND идентификатора нет: публичный канал из query отправителем не становится")
}

func TestBinaryPublishAcknowledgesReceiptAsText(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(postProto(t, binaryPublishTarget(),
		incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)))))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация подтверждается кодом 200")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"подтверждение приёма текстовое даже в бинарном режиме")
	assert.Equalf(t, "0", resp.Header.Get("Content-Length"), "длина ответа объявляется явно")
	assert.Emptyf(t, body(t, resp), "тело подтверждения пустое")
}

func TestBinaryPublishAnswersChannelStats(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(postProto(t, binaryPublishTarget(), statsBatch(
		&pb.ChannelId{Id: idBytes(t, chanPrivate), IsPrivate: true},
		&pb.ChannelId{Id: idBytes(t, chanOther), IsPrivate: true},
	)))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "запрос статистики обязан обслуживаться")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"ответ команды объявляется application/octet-stream")
	stats := batchOf(t, resp).GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 2, "ответ обязан описать оба запрошенных канала")
	assert.Equalf(t, idBytes(t, chanPrivate), stats[0].GetId(), "порядок каналов повторяет порядок запроса")
	assert.Truef(t, stats[0].GetIsPrivate(), "признак приватности возвращается тем же, каким пришёл")
}

func TestBinaryServerStatsIsRefusedToTrustedSource(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(postProto(t, binaryPublishTarget(), serverStatsBatch()))

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4014 отображается в HTTP 400")
	assert.Equalf(t, "4014: Request command is not allowed.", body(t, resp),
		"тело отказа — «<код>: <текст>» дословно (FR-25)")
	rec, ok := h.logs.find(refusedRecord)
	require.Truef(t, ok, "отказ доверенному источнику обязан оставлять запись, лог: %v", h.logs.all())
	assert.Equalf(t, "WARN", rec["level"], "уровень записи — warn: виден в журнале по умолчанию")
	assert.EqualValuesf(t, int(protocol.CodeCommandNotAllowed), rec["code"], "запись называет код отказа")
	assert.Equalf(t, []refusal{{"default", int(protocol.CodeCommandNotAllowed)}}, spy.publicationRefusals(),
		"метрика считает отказ")
}

func TestBinaryPublishAppliesBatchLimits(t *testing.T) {
	tests := map[string]struct {
		batch *pb.RequestBatch
		want  protocol.Code
	}{
		"сообщений больше предела": {batch: repeatedMessages(t, 101), want: protocol.CodeTooManyMessages},
		"каналов больше предела": {
			batch: incomingBatch(outgoing(`{"n":1}`, 60, repeatedReceivers(t, 101)...)),
			want:  protocol.CodeTooManyChannels,
		},
		"channelStats из 101 канала": {batch: statsBatch(repeatedChannelIDs(t, 101)...), want: protocol.CodeTooManyChannels},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)

			resp := h.do(postProto(t, binaryPublishTarget(), tt.batch))

			assert.Equalf(t, tt.want.HTTPStatus(), resp.StatusCode, "превышение предела отвечает своим статусом")
			assert.Equalf(t, tt.want.StatusText(), body(t, resp), "тело отказа — «<код>: <текст>» дословно")
		})
	}
}

func repeatedMessages(t *testing.T, count int) *pb.RequestBatch {
	t.Helper()
	msgs := make([]*pb.IncomingMessage, 0, count)
	for range count {
		msgs = append(msgs, outgoing(`{"n":1}`, 60, privateReceiver(t, chanPrivate)))
	}
	return &pb.RequestBatch{Requests: []*pb.Request{
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs[:1]}}},
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs[1:]}}},
	}}
}

func repeatedChannelIDs(t *testing.T, count int) []*pb.ChannelId {
	t.Helper()
	out := make([]*pb.ChannelId, 0, count)
	for range count {
		out = append(out, &pb.ChannelId{Id: idBytes(t, chanPrivate), IsPrivate: true})
	}
	return out
}

func repeatedReceivers(t *testing.T, count int) []*pb.Receiver {
	t.Helper()
	out := make([]*pb.Receiver, 0, count)
	for range count {
		out = append(out, privateReceiver(t, chanPrivate))
	}
	return out
}

// PHP режет получателей по сообщениям (pull 26.100, lib/protobuftransport.php:243-313).
func TestBinaryPublishOfPHPHitWithManyReceiversIsDelivered(t *testing.T) {
	for name, split := range map[string][]int{"[100+50]": {100, 50}, "[60+60]": {60, 60}} {
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t)
			hexOf := func(i int) string { return fmt.Sprintf("dd%030x", i) }
			first, last := hexOf(0), hexOf(split[0]+split[1]-1)
			cursorFirst := h.publish(t, first, `{"n":0}`, 3600)
			cursorLast := h.publish(t, last, `{"n":0}`, 3600)

			var msgs []*pb.IncomingMessage
			from := 0
			for i, n := range split {
				rcpt := make([]*pb.Receiver, 0, n)
				for j := range n {
					rcpt = append(rcpt, privateReceiver(t, hexOf(from+j)))
				}
				msgs = append(msgs, outgoing(fmt.Sprintf(`{"event":%d}`, i+1), 3600, rcpt...))
				from += n
			}

			resp := h.do(postProto(t, binaryPublishTarget(), incomingBatch(msgs...)))

			require.Equalf(t, http.StatusOK, resp.StatusCode, "хит PHP %s обязан приниматься, тело: %q", name, body(t, resp))
			require.NoError(t, resp.Body.Close())
			assert.Equalf(t, []string{`{"event":1}`}, h.catchUp(t, first, cursorFirst),
				"первое сообщение хита %s обязано дойти до своего первого получателя", name)
			assert.Equalf(t, []string{`{"event":2}`}, h.catchUp(t, last, cursorLast),
				"второе сообщение хита %s обязано дойти до своего последнего получателя", name)
		})
	}
}

func TestBinaryPublishSurvivesCancelledRequestContext(t *testing.T) {
	h := newFullHarness(t)
	cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)

	ctx, cancel := context.WithCancel(t.Context())
	r := postProto(t, binaryPublishTarget(),
		incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate))))
	r = r.WithContext(ctx)
	cancel()

	resp := h.do(r)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация обязана приниматься и от ушедшего издателя")
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, []string{`{"n":1}`}, h.catchUp(t, chanPrivate, cursor),
		"отменённый контекст запроса не должен отменять уже принятую публикацию")
}

type brokenStore struct {
	push.Store
}

func (s *brokenStore) Commit(context.Context, string, []push.Draft) ([]protocol.MessageID, error) {
	return nil, errors.New("хранилище недоступно")
}

func TestBinaryPublishHidesExecutionFailureAfterReceipt(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Store = &brokenStore{Store: memory.NewStore(memory.StoreOptions{})}
		o.Core = newCore(o)
	})

	resp := h.do(postProto(t, binaryPublishTarget(),
		incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)))))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "приём уже подтверждён, и отказ его не отменяет")
	assert.Emptyf(t, body(t, resp), "поверх подтверждения приёма отказ не дописывается")
	require.Eventuallyf(t, func() bool {
		_, ok := h.logs.find("публикация потеряна: mid не выдан")
		return ok
	}, wsWait, time.Millisecond, "отказ исполнения обязан быть виден в логе, лог: %v", h.logs.all())
}

func TestPublishExecutionFailureIsNotLoggedTwice(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) {
		o.Store = &brokenStore{Store: memory.NewStore(memory.StoreOptions{})}
		o.Core = newCore(o)
	})

	const publications = 5
	for range publications {
		resp := h.do(post(t, publishTarget(chanPrivate), `{"n":1}`))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "приём подтверждается до исполнения")
		require.NoError(t, resp.Body.Close())
		resp = h.do(postProto(t, binaryPublishTarget(),
			incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)))))
		require.Equalf(t, http.StatusOK, resp.StatusCode, "приём подтверждается до исполнения")
		require.NoError(t, resp.Body.Close())
	}

	assert.Equalf(t, 1, h.logs.count("публикация потеряна: mid не выдан"),
		"%d потерь подряд — одна запись ядра на окно, лог: %v", 2*publications, h.logs.all())
	assert.Zerof(t, h.logs.count("публикация не состоялась"),
		"обработчик не дублирует запись ядра уровнем выше debug, лог: %v", h.logs.all())
	assert.Zerof(t, h.logs.count(refusedRecord),
		"отказ исполнения — не отказ публикации по коду: его пишет ядро, лог: %v", h.logs.all())
}

func TestPublisherLeavingRightAfterAckDoesNotFailPublication(t *testing.T) {
	h := newFullHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	r := post(t, publishTarget(chanPrivate), `{"n":1}`).WithContext(ctx)
	r.Header.Set("Message-Expiry", "3600")
	resp := h.do(r)

	require.Equalf(t, http.StatusOK, status(t, resp), "приём подтверждается до исполнения")
	assert.Equalf(t, []string{`{"n":1}`}, h.catchUp(t, chanPrivate, protocol.MessageID{}),
		"публикация ушедшего издателя исполнена")
	assert.Zerof(t, h.logs.count("публикация не состоялась"),
		"уход издателя — не отказ публикации, лог: %v", h.logs.all())
}

func TestParseExpiryFollowsParseIntSemantics(t *testing.T) {
	cases := map[string]uint32{
		"3600":              3600,
		"3600abc":           3600,
		"+60":               60,
		"-60":               0,
		"навсегда":          0,
		"":                  0,
		"0":                 0,
		"99999999999999999": math.MaxUint32,

		"4294967294": math.MaxUint32 - 1,
		"4294967295": math.MaxUint32,
		"4294967296": math.MaxUint32,
		// Заголовок Node — latin1: 0xA0 считается пробелом parseInt.
		"\xa03600":     3600,
		"\xa0\xa0+60":  60,
		"\xa0-60":      0,
		"\xa0":         0,
		"\xa0 1":       1,
		"\xa0\t2":      2,
		"3600\xa0":     3600,
		"\xc2\xa03600": 0,
		"\xff3600":     0,
		"\uFFFD3600":   0,
	}

	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			assert.Equalf(t, want, parseExpiry(raw),
				"заголовок message-expiry %q обязан давать %d секунд", raw, want)
		})
	}
}

// Рекордер не обнаружит буферизацию ответа и переход на chunked.
func TestBinaryPublishAnswersBeforeStoreCommit(t *testing.T) {
	var store *gatedStore
	h := newFullHarness(t, func(o *tuning) {
		store = newGatedStore(o.Limits)
		o.Store = store
		o.Core = newCore(o)
	})
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)
	t.Cleanup(store.allow)

	raw, err := protocol.EncodeFrame(incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate))))
	require.NoErrorf(t, err, "батч обязан кодироваться")
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+binaryPublishTarget(), strings.NewReader(string(raw)))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")

	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(r)
	require.NoErrorf(t, err, "ответ обязан прийти, пока хранилище держит выдачу mid (ADR-0004)")

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация подтверждается кодом 200")
	assert.Equalf(t, int64(0), resp.ContentLength, "длина ответа объявлена нулём")
	assert.Emptyf(t, resp.TransferEncoding,
		"ответ не chunked: иначе издатель ждал бы закрывающий кусок до конца публикации")
	assert.Emptyf(t, body(t, resp), "тело подтверждения пустое")
	assert.Emptyf(t, store.committed, "к моменту ответа фиксация в хранилище не состоялась")

	store.allow()
	require.Eventuallyf(t, func() bool { return len(store.committed) == 1 },
		2*time.Second, time.Millisecond, "отпущенная публикация обязана дойти до записи")
}

func TestMixedBatchAnswersFrameAfterExecution(t *testing.T) {
	h := newFullHarness(t)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)
	cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)

	raw, err := protocol.EncodeFrame(&pb.RequestBatch{Requests: []*pb.Request{
		{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate))},
		}}},
		{Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{
			Channels: []*pb.ChannelId{{Id: idBytes(t, chanPrivate), IsPrivate: true}},
		}}},
	}})
	require.NoErrorf(t, err, "батч обязан кодироваться")

	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+binaryPublishTarget(), strings.NewReader(string(raw)))
	require.NoErrorf(t, err, "запрос обязан собираться")
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(r)
	require.NoErrorf(t, err, "ответ обязан прийти")

	require.Equalf(t, http.StatusOK, resp.StatusCode, "смешанный батч обязан обслуживаться")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"батч с командой-ответом отвечает кадром, а не подтверждением приёма")
	got := batchOf(t, resp)
	require.Lenf(t, got.GetResponses(), 1, "ответ есть только у channelStats")
	assert.Lenf(t, got.GetResponses()[0].GetChannelStats().GetChannels(), 1,
		"ответ статистики описывает запрошенный канал")

	assert.Equalf(t, []string{`{"n":1}`}, h.catchUp(t, chanPrivate, cursor),
		"публикующая часть смешанного батча обязана состояться")
}

// Векторы сняты с Node: Buffer.from(hex, "hex").toString().
func TestTextPublishReplacesInvalidUTF8LikeNode(t *testing.T) {
	const r = "�"
	vectors := []struct {
		name string
		in   string
		want string
	}{
		{"одиночный байт вне UTF-8", "\xff", r},
		{"оборванная трёхбайтовая", "\xe2\x82", r},
		{"оборванная трёхбайтовая перед ASCII", "\xe2\x82A", r + "A"},
		{"оборванная четырёхбайтовая в конце", "\xf0\x9f\x98", r},
		{"суррогат", "\xed\xa0\x80", r + r + r},
		{"избыточная запись", "\xc0\xaf", r + r},
		{"за пределом U+10FFFF", "\xf4\x90\x80\x80", r + r + r + r},
		{"хвост после ASCII", "abc\xff", "abc" + r},
		{"сам U+FFFD остаётся собой", "\xef\xbf\xbd", r},
		{"U+FFFD рядом с мусором", "\xef\xbf\xbd\xff\xef\xbf\xbd", r + r + r},
		{"кириллица без изменений", "привет", "привет"},
	}
	for _, storeName := range []string{"memory", "sqlite"} {
		t.Run(storeName, func(t *testing.T) {
			h := newFullHarness(t, func(o *tuning) {
				if storeName == "sqlite" {
					st, err := sqlite.NewStore(t.Context(), filepath.Join(t.TempDir(), "push.db"), sqlite.Options{
						MessageTTL: o.Limits.MessageTTL.Duration(), ChannelTTL: o.Limits.ChannelTTL.Duration(),
					})
					require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
					t.Cleanup(func() { _ = st.Close() })
					o.Store = st
				}
				o.Core = newCore(o)
			})
			for _, v := range vectors {
				cursor := h.publish(t, chanPrivate, `"опора"`, 3600)
				r := post(t, publishTarget(chanPrivate), v.in)
				r.Header.Set("Message-Expiry", "3600")
				require.NoError(t, h.do(r).Body.Close())

				assert.Equalf(t, []string{v.want}, h.catchUp(t, chanPrivate, cursor),
					"%s: тело %q обязано храниться и доставляться как строка Node %q", v.name, v.in, v.want)
			}
		})
	}
}
