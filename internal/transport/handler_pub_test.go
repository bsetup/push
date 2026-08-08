package transport

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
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
	target := "/bitrix/pub/?CHANNEL_ID=" + hexChannel
	for _, q := range query {
		target += "&" + q
	}
	return target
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
func (h *harness) subscriberRaw(t *testing.T, channelID string) <-chan *http.Response {
	t.Helper()
	before := h.core.Hub().Channels()
	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTargetRaw(channelID))) }()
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
			// Запись отложена и ответа не ждёт (ADR-0004): без ожидания случай
			// «сообщение не сохранено» был бы неотличим от «ещё не сохранено».
			h.core.Wait()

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
	h.core.Wait()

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
	h.core.Wait()

	sub, err := h.core.Subscribe(t.Context(), push.SubscribeRequest{
		Tenant: h.tenantOf(t, "", ""),
		Refs:   []channel.Ref{{Private: mustID(t, chanPrivate)}},
		Cursor: anchor,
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
	h.core.Wait()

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
	h.core.Wait()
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

	resp := h.do(post(t, "/bitrix/pub/?CHANNEL_ID=мусор", `{"n":1}`))

	assert.Equalf(t, http.StatusOK, resp.StatusCode,
		"ответ ушёл до разбора CHANNEL_ID и отказом стать уже не может")
	require.NoError(t, resp.Body.Close())
	rec, ok := h.logs.find("публикация не состоялась")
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

// gatedStore — хранилище, у которого выдача mid ждёт разрешения теста, а
// каждая запись отмечается в канале. Так порядок «ответ раньше хранилища»
// проверяется синхронизацией, а не таймингом: пока NextID держат, Append не
// может быть вызван по построению — он идёт после выдачи идентификатора.
type gatedStore struct {
	push.Store
	allowed  chan struct{}
	release  sync.Once
	appended chan struct{}
}

// allow отпускает выдачу mid. Идемпотентна: случай отпускает хранилище сам, а
// t.Cleanup — ещё раз, чтобы упавшее утверждение не оставило обработчик
// заблокированным навсегда и не превратило падение в зависание.
func (s *gatedStore) allow() { s.release.Do(func() { close(s.allowed) }) }

func newGatedStore(limits config.Limits) *gatedStore {
	return &gatedStore{
		Store: memory.NewStore(memory.StoreOptions{
			MessageTTL: limits.MessageTTL.Duration(), ChannelTTL: limits.ChannelTTL.Duration(),
		}),
		allowed:  make(chan struct{}),
		appended: make(chan struct{}, 1),
	}
}

func (s *gatedStore) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	<-s.allowed
	return s.Store.NextID(ctx, tenant)
}

func (s *gatedStore) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	err := s.Store.Append(ctx, tenant, msg, rcpt)
	select {
	case s.appended <- struct{}{}:
	default:
	}
	return err
}

// Ответ публикации не ждёт хранилища (ADR-0004): 200 уходит раньше, чем
// Store.Append вообще вызван. Хранилище здесь держит выдачу mid, поэтому
// «раньше» — это утверждение о порядке, а не о скорости: пока NextID не
// отпущен, публикация не началась вовсе.
func TestPublishAnswersBeforeStoreAppend(t *testing.T) {
	var store *gatedStore
	h := newFullHarness(t, func(o *tuning) {
		store = newGatedStore(o.Limits)
		o.Core = newCore(store, o.Limits, o.Logger)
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
	assert.Emptyf(t, store.appended, "к моменту ответа запись в хранилище не начиналась")

	store.allow()
	require.Eventuallyf(t, func() bool { return len(store.appended) == 1 },
		2*time.Second, time.Millisecond, "отпущенная публикация обязана дойти до записи")
}

// binaryMode=true на публикации — это шаг 8: тело в нём protobuf RequestBatch,
// и опубликовать его как текст значило бы разослать подписчикам бинарные байты
// под видом сообщения. До шага 8 маршрут отвечает 501 с записью в лог: молча
// подменять формат нельзя (docs/compatibility.md §1.4, FR-21).
func TestPublishRejectsBinaryModeUntilStep8(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriber(t, chanPrivate)

	resp := h.do(post(t, publishTarget(chanPrivate, "binaryMode=true"), "\x0a\x02\x08\x01"))

	assert.Equalf(t, http.StatusNotImplemented, resp.StatusCode,
		"бинарная публикация ещё не реализована и обязана отвечать явным отказом")
	require.NoError(t, resp.Body.Close())
	rec, ok := h.logs.find("binaryMode на публикации ещё не реализован")
	require.Truef(t, ok, "шов шага 8 обязан быть виден в логе, лог: %v", h.logs.all())
	assert.NotEmptyf(t, rec["request_id"], "запись запроса обязана нести request_id (NFR-15)")

	assert.Emptyf(t, bodies(frames(t, <-done)),
		"тело protobuf не должно уходить подписчику как текстовое сообщение")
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
	}

	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			assert.Equalf(t, want, parseExpiry(raw),
				"заголовок message-expiry %q обязан давать %d секунд", raw, want)
		})
	}
}
