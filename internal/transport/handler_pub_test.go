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

// publishTarget — путь публикации. Подписи приватного канала здесь нет
// намеренно: маршрут доверенный, и verifySignature на нём false
// (docs/compatibility.md §3.5).
func publishTarget(hexChannel string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/pub/?CHANNEL_ID=" + hexChannel}, query...), "&")
}

// Публикация подтверждается кодом 200 с пустым телом: это ACK приёма, а не
// подтверждение доставки (docs/compatibility.md §1.4, ADR-0004). Заголовки —
// те же, что у остальных текстовых ответов (§2.3).
func TestPublishAnswers200WithEmptyBody(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(post(t, publishTarget(chanPrivate), `{"module_id":"im"}`))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация подтверждается кодом 200")
	assert.Emptyf(t, body(t, resp), "тело ответа публикации пустое: PHP его не разбирает")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"Content-Type ответа публикации — text/plain (docs/compatibility.md §2.3)")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"),
		"разрешающий заголовок CORS стоит на каждом ответе")
}

// subscriber паркует long-poll на приватном канале и дожидается, пока подписка
// встанет в реестр: иначе публикация ушла бы раньше подписки, и тест проверял
// бы докачку вместо живой доставки.
func (h *harness) subscriber(t *testing.T, hexChannel string) <-chan *http.Response {
	t.Helper()
	return h.subscriberRaw(t, channelID(t, hexChannel))
}

// subscriberRaw — то же для готового значения CHANNEL_ID: подписка на пару
// private:public собирается иначе, чем на одиночный приватный канал.
func (h *harness) subscriberRaw(t *testing.T, channelID string, query ...string) <-chan *http.Response {
	t.Helper()
	before := h.core.Hub().Channels()
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTargetRaw(channelID, query...))) }()
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > before },
		2*time.Second, time.Millisecond, "подписка обязана попасть в реестр соединений до публикации")
	return done
}

// Тело запроса целиком становится телом ровно одного сообщения и доходит до
// подписчика сырым (FR-22, FR-23). Получатели берутся из query CHANNEL_ID, а
// не из тела (docs/compatibility.md §1.4).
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

// Канал с публичной частью даёт двух получателей, а не одного: приватного и
// публичного (docs/compatibility.md §3.1). Подписчик здесь объявил ту же
// публичную часть при другой приватной — дойти до него сообщение может только
// публичным получателем.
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

// catchUp — докачка по курсору: чем видно, попало сообщение в хранилище или
// нет. Ответ публикации собственного идентификатора не несёт, поэтому курсор
// берётся от опорного сообщения, опубликованного до случая.
func (h *harness) catchUp(t *testing.T, hexChannel string, cursor protocol.MessageID) []string {
	t.Helper()
	resp := h.do(get(t, subscribeTarget(t, hexChannel, "mid="+cursor.String())))
	return bodies(frames(t, resp))
}

// Заголовок message-expiry задаёт TTL сообщения в секундах (FR-29,
// docs/compatibility.md §2.2). Без него expiry равен нулю: сообщение получает
// mid и уходит живым подписчикам, но в хранилище не попадает и по курсору не
// докачивается (FR-28).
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
			require.NoError(t, h.do(r).Body.Close())
			// Обработчик возвращается, когда группа исполнена (ADR-0039):
			// «сообщение не сохранено» здесь не может значить «ещё не
			// сохранено».

			assert.Equalf(t, tt.want, h.catchUp(t, chanPrivate, anchor),
				"докачка обязана показывать ровно то, что попало в хранилище")
		})
	}
}

// Тело подставляется в кадр сырым, без экранирования (FR-23, ADR-0017):
// угловые скобки, амперсанд и кавычки доходят до подписчика теми же байтами.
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

// Тело, не разбираемое как JSON, публикуется всё равно — это поведение самого
// протокола, а не дефект сервера (FR-23, docs/compatibility.md §6.3).
// Предупреждение пишется здесь, на приёме, а не только при отдаче подписчику:
// иначе публикация без единого живого подписчика не оставила бы следа вовсе.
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

// Отправителя проставляет сервер, и на доверенном маршруте это BACKEND
// (FR-08, FR-12): значение из запроса не читается вовсе.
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

// Несколько сообщений в ответе конкатенируются без разделителя — границей
// служат сами маркеры (FR-22, docs/compatibility.md §6.1). Проверяется на
// докачке: живая доставка отдаёт по одному сообщению на ответ.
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

// Один POST несёт список каналов через «/» — так PHP рассылает одно событие
// сразу всем получателям, до nginx_command_per_hit (100) каналов на запрос
// (docs/compatibility.md §3.1). Тело при этом остаётся одним сообщением.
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

// Издатель уходит сразу за ответом: PHP ставит таймаут чтения в одну секунду и
// сам ответ не разбирает (ADR-0004), а net/http на закрытие клиента отменяет
// контекст запроса. Публикация обязана это пережить — она начинается уже после
// ответа, и отменённое здесь сообщение не увидел бы никто, а издатель узнал бы
// об этом никак.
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

// Маршрут публикации доверенный, и подпись приватного канала на нём не
// проверяется, даже если прислана и не сходится (docs/compatibility.md §3.5).
// Подпись пары private:public проверяется всё равно — это единственная проверка
// подписи на доверенном маршруте, и пропустить её нельзя (FR-06).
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

// Пустое тело — тихий выход оригинала: ответ 200 уже ушёл, а публиковать
// нечего (docs/compatibility.md §1.4). Совсем молча выходить нельзя: пустая
// публикация означает поломку на стороне портала, и единственный её след —
// запись в логе (NFR-13).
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

// Неразобранный CHANNEL_ID клиенту уже не сообщить — ответ 200 ушёл раньше
// разбора (ADR-0004). Единственный след отказа — запись в логе, и она обязана
// быть: у оригинала такой запрос заканчивается вовсе ничем (NFR-13).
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

// Тело без объявленной длины (Transfer-Encoding: chunked) проверкой
// Content-Length не ловится — его отсекает http.MaxBytesReader уже при чтении,
// и эта ошибка обязана становиться тем же 413 (FR-20). Шаг 6 проверял
// отображение прямым вызовом: обработчиков, читающих тело, тогда не было
// вовсе.
func TestPublishRejectsOversizedChunkedBody(t *testing.T) {
	h := newFullHarness(t, func(o *tuning) { o.Limits.MaxPayload = 64 })
	done := h.subscriber(t, chanPrivate)

	r := post(t, publishTarget(chanPrivate), strings.Repeat("x", 65))
	// Так выглядит тело, длину которого клиент не объявил: до чтения его
	// размер неизвестен, и порог держит только MaxBytesReader.
	r.ContentLength = -1
	r.TransferEncoding = []string{"chunked"}

	resp := h.do(r)

	assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode,
		"переполнение MaxBytesReader — транспортный отказ 413, а не 500")
	require.NoError(t, resp.Body.Close())
	assert.Emptyf(t, bodies(frames(t, <-done)), "отклонённое по размеру тело публиковаться не должно")
}

// gatedStore — хранилище, у которого фиксация ждёт разрешения теста, а
// каждая состоявшаяся фиксация отмечается в канале. Так порядок «ответ раньше
// хранилища» проверяется синхронизацией, а не таймингом: пока фиксацию держат,
// ни mid, ни записи нет по построению.
type gatedStore struct {
	push.Store
	allowed   chan struct{}
	release   sync.Once
	committed chan struct{}
}

// allow отпускает фиксацию. Идемпотентна: случай отпускает хранилище сам, а
// t.Cleanup — ещё раз, чтобы упавшее утверждение не оставило обработчик
// заблокированным навсегда и не превратило падение в зависание.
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

// Ответ публикации не ждёт хранилища (ADR-0004): 200 уходит раньше, чем
// фиксация состоялась. Хранилище здесь держит фиксацию, поэтому «раньше» —
// это утверждение о порядке, а не о скорости: пока фиксация не отпущена, ни
// mid, ни записи нет.
func TestPublishAnswersBeforeStoreCommit(t *testing.T) {
	var store *gatedStore
	h := newFullHarness(t, func(o *tuning) {
		store = newGatedStore(o.Limits)
		o.Store = store
		o.Core = newCore(o)
	})
	// Ответ обязан уехать клиенту раньше публикации, а не остаться в буфере
	// сервера до возврата обработчика — значит нужен настоящий слушатель.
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

// --- бинарная публикация (FR-21) ---

// binaryPublishTarget — путь бинарной публикации. CHANNEL_ID здесь стоит
// намеренно: получатели в этом режиме приходят полем сообщения, и query не
// должен на них влиять вовсе (docs/compatibility.md §1.4).
func binaryPublishTarget() string {
	return "/bitrix/pub/?binaryMode=true&hostname=portal.example"
}

// Обрабатывается весь RequestBatch, а не только requests[0] (ADR-0032), и
// каждое сообщение каждого Request доходит до получателя.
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

// Тело — ровно одно сообщение RequestBatch, записанное как есть, без
// length-префикса (FR-21, docs/compatibility.md §7.1). Отрицательная строка без
// положительной ничего не доказывала бы: 4013 отдаётся и на пустой батч.
func TestBinaryPublishExpectsNoLengthPrefix(t *testing.T) {
	batch := incomingBatch(outgoing(`{"n":1}`, 3600, privateReceiver(t, chanPrivate)))
	raw, err := protocol.EncodeFrame(batch)
	require.NoErrorf(t, err, "батч обязан кодироваться")

	// Префикс — varint длины, как его написал бы protodelim. Сам байт при этом
	// остаётся законным ключом поля protobuf, поэтому «разбор отказал» — не
	// свойство префикса, а совпадение; доказательство здесь положительное: те же
	// байты без префикса доходят до получателя, с префиксом — нет.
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

// Режим выбирает только query: тот же Content-Type без binaryMode=true
// обрабатывается легаси-текстом, потому что PHP заголовок не выставляет вовсе
// (FR-21, docs/compatibility.md §2.1).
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

// Отправителем доверенного маршрута сервер ставит BACKEND без идентификатора —
// даже когда в query стоит CHANNEL_ID с публичной частью (FR-12).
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

// Публикация подтверждается тем же пустым 200 в text/plain, что и текстовая:
// это connection.close(200) оригинала, а не ResponseBatch
// (docs/compatibility.md §1.6).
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

// Команда с ответом отвечает кадром ResponseBatch в application/octet-stream —
// именно это разбирает PHP-модуль, опрашивая присутствие каналов
// (docs/compatibility.md §1.4).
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

// Команды serverStats нет и у доверенного источника (ADR-0064): бинарный батч
// с ней на /pub/ получает 400 и «4014: Request command is not allowed.», как
// registration, а отказ, как и любой отказ публикации портала, оставляет запись
// warn и считается (NFR-13).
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

// Лимиты действуют и на бинарном пути (FR-34, ADR-0032): сообщения — суммой по
// батчу, каналы — на каждый список.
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

// repeatedMessages — батч из count одинаковых сообщений, разложенных по двум
// Request: предел сообщений считается по батчу, а не по отдельному Request
// (ADR-0032).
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

// Хит PHP-модуля — один POST с одним Request, в котором событие порезано на
// сообщения по max_channels получателей (protobuftransport.php:243-313). Хит
// [100+50] — одно событие на сто пятьдесят пользователей, [60+60] — два события
// по шестьдесят: оба принимаются и доходят до получателей обоих сообщений. До
// шага 17 лимит каналов был суммой по батчу, и такой хит получал 4018, которого
// PHP не читает (П2-01, блокер Б2).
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

// Публикация переживает уход издателя: PHP не разбирает ответ и закрывает
// соединение, а net/http на это отменяет контекст запроса — на нём сообщение
// терялось бы в выдаче mid (ADR-0004).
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

// brokenStore — хранилище, у которого фиксация отказывает: так наблюдается
// отказ исполнения уже после отправленного подтверждения приёма.
type brokenStore struct {
	push.Store
}

func (s *brokenStore) Commit(context.Context, string, []push.Draft) ([]protocol.MessageID, error) {
	return nil, errors.New("хранилище недоступно")
}

// После подтверждения приёма второй статус в ответ уже не вписать: отказ
// исполнения виден только в логе (ADR-0004, NFR-13). Статус остаётся 200 в
// любом случае — доказывает утверждение о теле.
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

// Отказ исполнения ядро записывает само — одной записью на окно по арендатору
// (П6-12); обработчик к ней ничего уровнем error не добавляет: иначе каждая
// публикация при недоступном хранилище давала бы две записи об одном и том же
// и прореживание в ядре ничего бы не стоило.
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

// Издатель уходит сразу за ответом — PHP не ждёт ничего, кроме 200 (ADR-0004),
// и net/http на этом отменяет контекст запроса. Публикация от этого не
// отказывает: её ожидание идёт на контексте, отвязанном от отмены, и в журнале
// нет ни отказа, ни повода о нём писать. Запрос здесь приходит уже с
// отменённым контекстом — так уход издателя случается раньше ожидания
// наверняка.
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

// Разбор заголовка повторяет parseInt(value, 10) оригинала, а не строгий
// strconv: значение обрывается на первом нецифровом символе, а не отвергается
// целиком. Отличие наблюдаемо только на мусорном заголовке — PHP шлёт
// (int)$expiry, — но воспроизводится, а не «чинится» (docs/compatibility.md §2.2).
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
		// Граница переполнения: последнее представимое значение и следующее
		// за ним — потолок.
		"4294967294": math.MaxUint32 - 1,
		"4294967295": math.MaxUint32,
		"4294967296": math.MaxUint32,
		// Строка заголовка у Node — latin1, и байт 0xA0 в ней — NBSP, пробел
		// для parseInt: оригинал его пропускает (аудит П11-13).
		"\xa03600":     3600,
		"\xa0\xa0+60":  60,
		"\xa0-60":      0,
		"\xa0":         0,
		"\xa0 1":       1, // находка фаззера: parseInt пропускает любую смесь пробелов
		"\xa0\t2":      2,
		"3600\xa0":     3600,
		"\xc2\xa03600": 0, // NBSP в UTF-8 — два байта, и первый для parseInt не пробел
		"\xff3600":     0, // прочие байты latin1 для parseInt не пробелы
		"\uFFFD3600":   0,
	}

	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			assert.Equalf(t, want, parseExpiry(raw),
				"заголовок message-expiry %q обязан давать %d секунд", raw, want)
		})
	}
}

// Подтверждение приёма уходит раньше, чем публикация вообще началась
// (ADR-0004). Нужен настоящий слушатель: рекордер не буферизует ответ и не
// выбирает кодирование тела, поэтому ни отсутствие явной отправки, ни переход
// на chunked на нём не видны.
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

// Батч, смешавший публикацию с командой, у которой есть ответ, отвечает кадром
// после исполнения — подтверждения приёма у него нет (ADR-0022). Проверяется на
// живом слушателе: ушедшее подтверждение объявило бы нулевую длину, и кадр
// ответа до клиента бы не доехал.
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

// Тело текстовой публикации, не являющееся UTF-8, становится строкой так же,
// как у оригинала: requestBody.toString() (routing.js:123) заменяет каждую
// максимальную неполную последовательность на U+FFFD (алгоритм WHATWG).
// Векторы сняты с Node: Buffer.from(hex, "hex").toString(). Иначе такое тело
// было «ядовитым»: memory отдавал его как есть, а sqlite и redis не могли его
// записать — protobuf не кодирует строку не в UTF-8 (П2-06, П5-13).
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
