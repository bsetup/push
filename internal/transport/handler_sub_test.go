package transport

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// body читает и закрывает тело ответа.
func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")
	require.NoError(t, resp.Body.Close())
	return string(raw)
}

// frames разбирает легаси-поток ответа в кадры: ассершны сравнивают тела и
// идентификаторы, а не байты целиком.
func frames(t *testing.T, resp *http.Response) []protocol.LegacyFrame {
	t.Helper()
	got, err := protocol.DecodeLegacy(body(t, resp))
	require.NoErrorf(t, err, "тело ответа подписки обязано быть легаси-потоком")
	return got
}

func bodies(fs []protocol.LegacyFrame) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Text)
	}
	return out
}

// batchOf разбирает тело бинарного ответа: один кадр ResponseBatch без
// length-префикса (FR-21, site/content/docs/compatibility/formats.md §7.1).
func batchOf(t *testing.T, resp *http.Response) *pb.ResponseBatch {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")
	require.NoError(t, resp.Body.Close())

	batch := &pb.ResponseBatch{}
	require.NoErrorf(t, protocol.DecodeFrame(raw, batch),
		"тело бинарного ответа обязано разбираться как ResponseBatch, а не как %q", raw)
	return batch
}

// messagesOf — сообщения единственного ответа батча.
func messagesOf(t *testing.T, batch *pb.ResponseBatch) []*pb.OutgoingMessage {
	t.Helper()
	require.Lenf(t, batch.GetResponses(), 1,
		"сообщения подписки уходят одним Response, а не по Response на сообщение")
	return batch.GetResponses()[0].GetOutgoingMessages().GetMessages()
}

func messageBodies(msgs []*pb.OutgoingMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.GetBody())
	}
	return out
}

func optionsRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, target, nil)
	r.RemoteAddr = testPeerAddr
	return r
}

// --- CORS ---

// CORS-preflight обслуживается только на маршруте подписки и отвечает 200 с
// полным набором заголовков дословно (FR-19, site/content/docs/compatibility/requests.md §2.3).
// Оба пути маршрута sub равноправны: preflight приходит и на sub, и на subws.
func TestOptionsOnSubscribeRouteAnswersCORSPreflight(t *testing.T) {
	h := newFullHarness(t)

	for _, path := range []string{"/bitrix/sub/", "/bitrix/subws/"} {
		t.Run(path, func(t *testing.T) {
			resp := h.do(optionsRequest(t, path))

			assert.Equalf(t, http.StatusOK, resp.StatusCode, "preflight на %s обязан отвечать 200", path)
			assert.Emptyf(t, body(t, resp), "тело preflight пустое")
			assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "Content-Type preflight — text/plain")
			assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "preflight разрешает любой источник")
			assert.Equalf(t, "POST, GET, DELETE, OPTIONS", resp.Header.Get("Access-Control-Allow-Methods"),
				"набор методов preflight воспроизводится дословно")
			assert.Equalf(t, "If-Modified-Since, If-None-Match", resp.Header.Get("Access-Control-Allow-Headers"),
				"набор заголовков preflight воспроизводится дословно")
			assert.Emptyf(t, resp.Header.Get("Access-Control-Expose-Headers"),
				"набор заголовков preflight снят со стенда и Expose-Headers не содержит (§11.1)")
		})
	}
}

// На pub и rest правило CORS не распространяется: OPTIONS там —
// обычный метод маршрута (site/content/docs/compatibility/requests.md §2.3).
func TestOptionsOnOtherRoutesIsNotPreflight(t *testing.T) {
	h := newFullHarness(t)

	for _, path := range []string{"/bitrix/pub/", "/bitrix/rest/"} {
		t.Run(path, func(t *testing.T) {
			resp := h.do(optionsRequest(t, path))
			defer func() { require.NoError(t, resp.Body.Close()) }()

			assert.Emptyf(t, resp.Header.Get("Access-Control-Allow-Methods"),
				"preflight обслуживается только на маршруте подписки, а не на %s", path)
		})
	}
}

// Preflight не зависит от маршрутов соседей: слушатель, поднявший только sub,
// отвечает на него так же (FR-46).
func TestOptionsPreflightWorksOnSubOnlyListener(t *testing.T) {
	h := newHarness(t, []string{config.RouteSub})

	resp := h.do(optionsRequest(t, "/bitrix/sub/"))
	defer func() { require.NoError(t, resp.Body.Close()) }()

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "preflight обязан работать на слушателе только с маршрутом sub")
}

// --- long-polling ---

// Таймаут ожидания defaultPollTimeout принадлежит внешнему контракту и равен
// сорока секундам (FR-13, site/content/docs/compatibility/routes.md §1.5). Остальные тесты гоняют
// его укороченным (testPoll), саму величину проверяет этот.
func TestDefaultPollTimeoutIsFortySeconds(t *testing.T) {
	assert.Equalf(t, 40*time.Second, defaultPollTimeout,
		"таймаут long-polling без курсора зашит контрактом и настройки не имеет")
}

// Нижняя граница limits.online_ttl в config — ожидание long-polling
// (ADR-0079): метку опроса продлевает только подписка. Валидатор не видит
// defaultPollTimeout, и разъезд значений этот тест называет прямо.
func TestMinOnlineTTLIsPollTimeout(t *testing.T) {
	assert.Equalf(t, defaultPollTimeout, config.MinOnlineTTL,
		"граница online_ttl обязана совпадать с ожиданием long-polling: иначе метка опроса истекает посреди него")
}

// Без курсора и без сообщений соединение висит до таймаута и отвечает 304 с
// пустым телом, литеральным Expires и пустым Last-Message-Id: истории у канала
// нет (FR-13).
func TestSubscribeTimesOutWith304(t *testing.T) {
	h := newFullHarness(t)

	started := time.Now()
	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "истёкший long-poll отвечает 304")
	assert.Emptyf(t, body(t, resp), "тело ответа по таймауту пустое")
	assert.Equalf(t, "Thu, 01 Jan 1973 11:11:01 GMT", resp.Header.Get("Expires"),
		"Expires по таймауту — литерал оригинала, а не вычисляемая дата")
	assert.Emptyf(t, resp.Header.Get("Last-Message-Id"),
		"у канала без истории последнего идентификатора нет — заголовок пуст")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит на каждом ответе")
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"браузеру обязан быть виден заголовок курсора")
	assert.GreaterOrEqualf(t, time.Since(started), testPoll,
		"ответ по таймауту обязан прийти не раньше самого таймаута, иначе long-poll превращается в busy-loop")
	assert.Lessf(t, time.Since(started), 3*testPoll,
		"и не позже него: критерий шага говорит «не позже 40 секунд ожидания» (FR-13)")
}

// По таймауту без курсора заголовок несёт реальный последний идентификатор
// канала (FR-13): с него клиент продолжит докачку следующим запросом.
func TestSubscribeTimeoutCarriesRealLastMessageID(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
	defer func() { require.NoError(t, resp.Body.Close()) }()

	assert.Equalf(
		t,
		http.StatusNotModified,
		resp.StatusCode,
		"накопленное без курсора не отдаётся: клиент подписался «с нуля»",
	)
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
		"по таймауту без курсора отдаётся последний идентификатор канала")
}

// С курсором накопленное отдаётся немедленно, и само сообщение курсора второй
// раз не приходит (FR-14).
func TestSubscribeWithCursorReturnsBacklogWithoutCursorMessage(t *testing.T) {
	h := newFullHarness(t)
	first := h.publish(t, chanPrivate, `{"n":1}`, 60)
	h.publish(t, chanPrivate, `{"n":2}`, 60)
	third := h.publish(t, chanPrivate, `{"n":3}`, 60)

	started := time.Now()
	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+first.String())))

	assert.Equalf(t, http.StatusOK, resp.StatusCode, "докачка по курсору отвечает 200")
	assert.Equalf(t, third.String(), resp.Header.Get("Last-Message-Id"),
		"заголовок несёт наибольший идентификатор ответа: с него клиент продолжит докачку")
	assert.Lessf(t, time.Since(started), testPoll,
		"непустая докачка отдаётся немедленно, а не по истечении таймаута")
	assert.Equalf(t, []string{`{"n":2}`, `{"n":3}`}, bodies(frames(t, resp)),
		"докачка возвращает только то, что строго позже курсора, и несколько сообщений идут одним ответом")
}

// Пустая выборка по курсору не закрывает ожидание: соединение висит как
// обычный long-poll и по таймауту возвращает переданный курсор, не обращаясь
// к хранилищу (FR-14, site/content/docs/compatibility/routes.md §1.5, п. 2).
func TestSubscribeWithEmptyBacklogWaitsAndEchoesCursor(t *testing.T) {
	h := newFullHarness(t)
	h.publish(t, chanPrivate, `{"n":1}`, 60)
	// Курсор заведомо больше любого выданного: докачка пуста, а реальный
	// последний идентификатор канала с ним не совпадает, поэтому по значению
	// заголовка видно, ходили ли в хранилище.
	future, err := protocol.NewMessageID(time.Now().Add(time.Hour), 1)
	require.NoErrorf(t, err, "курсор из будущего обязан собираться")

	started := time.Now()
	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+future.String())))

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "пустая докачка обязана дожидаться таймаута")
	assert.GreaterOrEqualf(t, time.Since(started), testPoll,
		"немедленный ответ на пустую выборку превратил бы long-polling в busy-loop опроса")
	assert.Lessf(t, time.Since(started), 3*testPoll, "и не позже таймаута (FR-13)")
	assert.Equalf(t, future.String(), resp.Header.Get("Last-Message-Id"),
		"по таймауту с курсором возвращается переданный курсор, а не значение хранилища")
	assert.Emptyf(t, body(t, resp), "тело ответа по таймауту пустое")
}

// Опубликованное сообщение закрывает ожидание: одно сообщение — один ответ
// (site/content/docs/compatibility/routes.md §1.5 п.3).
func TestSubscribeAnswersFirstLiveMessage(t *testing.T) {
	h := newFullHarness(t)

	done := make(chan *http.Response, 1)
	go func() { done <- h.do(get(t, subscribeTarget(t, chanPrivate))) }()

	// Подписка обязана встать в реестр раньше публикации, иначе тест проверял
	// бы докачку, а не живую доставку.
	require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > 0 },
		2*time.Second, time.Millisecond, "подписка обязана попасть в реестр соединений")
	mid := h.publish(t, chanPrivate, `{"n":7}`, 60)

	resp := <-done
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "живое сообщение отдаётся кодом 200")
	assert.Equalf(t, mid.String(), resp.Header.Get("Last-Message-Id"),
		"заголовок несёт идентификатор доставленного сообщения")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "ответ подписки — text/plain")
	got := frames(t, resp)
	require.Lenf(t, got, 1, "одно сообщение — один ответ")
	assert.Equalf(t, `{"n":7}`, got[0].Text, "тело подставляется сырым, без экранирования")
	assert.Equalf(t, mid.String(), got[0].MID.String(), "mid кадра совпадает с заголовком")
}

// Отказ маршрута подписки несёт Access-Control-Expose-Headers: контракт
// задаёт заголовок на ответы sub без оговорок (site/content/docs/compatibility/requests.md §2.3), и
// обвязка маршрута ставит его на все ответы, успешные и отказные.
func TestSubscribeErrorCarriesExposeHeaders(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/sub/"))

	require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "запрос без CHANNEL_ID отвергается")
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"заголовок принадлежит всем ответам маршрута подписки, включая отказы")
	require.NoError(t, resp.Body.Close())
}

// Остановка процесса отменяет контекст припаркованного опроса с причиной
// ErrShutdown, но ответ 304 доезжает до клиента и несёт настоящий курсор (см.
// writeTimeout). С пустым заголовком клиент переподключился бы «с нуля» и
// потерял всё, что опубликовано до его возвращения (FR-13).
func TestSubscribeOnCancelledContextStillCarriesLastMessageID(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	ctx, cancel := context.WithCancelCause(t.Context())
	r := get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)
	cancel(ErrShutdown)

	resp := h.do(r)

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "прерванный опрос отвечает 304, как по таймауту")
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
		"курсор обязан быть настоящим и на ответе вдогонку остановке")
	require.NoError(t, resp.Body.Close())
}

// lastIDCounter — хранилище, считающее чтения последнего идентификатора и
// отказывающее им: по нему видно, сходил ли опрос в хранилище.
type lastIDCounter struct {
	push.Store
	mu    sync.Mutex
	calls int
}

func (s *lastIDCounter) LastID(context.Context, string, []channel.Ref) (protocol.MessageID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return protocol.MessageID{}, errors.New("хранилище не ответило")
}

func (s *lastIDCounter) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Клиент, бросивший припаркованный опрос, не остановка процесса: отвечать ему
// некому, курсор читать незачем. Обрыв не идёт в хранилище за последним mid
// и не пишет записей об остановке, иначе запись «на остановке» называла бы
// ложную причину.
func TestClientLeavingLongPollIsNotTakenForShutdown(t *testing.T) {
	store := &lastIDCounter{Store: memory.NewStore(memory.StoreOptions{})}
	h := newFullHarness(t, func(o *tuning) {
		o.Store = store
		o.Core = newCore(o)
	})

	ctx, cancel := context.WithCancel(t.Context())
	r := get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)
	cancel()
	require.NoError(t, h.do(r).Body.Close())

	assert.Zerof(t, store.count(), "ушедшему клиенту курсор не нужен: хранилище опрашиваться не должно")
	for _, rec := range h.logs.all() {
		assert.NotContainsf(t, rec["msg"], "остановк", "обрыв опроса клиентом — не остановка процесса: %v", rec)
	}
}

// Завершившийся запрос снимает соединение с учёта: иначе реестр рос бы на
// каждом опросе клиента, а на тихом канале опрос идёт раз в defaultPollTimeout.
func TestSubscribeUnsubscribesWhenRequestEnds(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
	require.NoError(t, resp.Body.Close())

	assert.Zerof(t, h.core.Hub().Channels(), "завершённый long-poll не должен оставлять соединение в реестре")
}

// Неразобранный CHANNEL_ID отбрасывает весь список и даёт 4010 (FR-03, FR-01).
func TestSubscribeRejectsWrongChannelID(t *testing.T) {
	h := newFullHarness(t)

	cases := map[string]string{
		"параметра нет":        "/bitrix/sub/",
		"пустое значение":      "/bitrix/sub/?CHANNEL_ID=",
		"не по грамматике":     "/bitrix/sub/?CHANNEL_ID=garbage",
		"верхний регистр":      "/bitrix/sub/?CHANNEL_ID=AA000000000000000000000000000001." + signPrivate(t, chanPrivate),
		"подпись не сошлась":   "/bitrix/sub/?CHANNEL_ID=" + chanPrivate + "." + signPrivate(t, chanOther),
		"подписи нет вовсе":    "/bitrix/sub/?CHANNEL_ID=" + chanPrivate,
		"обрыв одного из двух": "/bitrix/sub/?CHANNEL_ID=" + channelID(t, chanPrivate) + "/garbage",
	}

	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			resp := h.do(get(t, target))

			assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "4010 отображается в HTTP 400")
			assert.Equalf(t, "4010: Wrong Channel Id.", body(t, resp), "тело отказа — «<код>: <текст>» дословно (FR-25)")
			assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "тело отказа — text/plain даже на JSON-маршрутах")
		})
	}
}

// Last-Message-Id — наибольший mid ответа, а не mid последнего элемента (см.
// lastMessageID). Since отдаёт по возрастанию, а живая доставка — одно
// сообщение, поэтому неупорядоченный список естественным путём не приходит, и
// правило проверяется прямым вызовом writeMessages.
func TestLastMessageIDIsMaximumNotLastInOrder(t *testing.T) {
	h := newFullHarness(t)
	older, err := protocol.NewMessageID(time.Unix(1786000000, 0), 1)
	require.NoErrorf(t, err, "идентификатор обязан собираться")
	newer, err := protocol.NewMessageID(time.Unix(1786000000, 0), 2)
	require.NoErrorf(t, err, "идентификатор обязан собираться")

	for _, target := range []string{"/bitrix/sub/", "/bitrix/sub/?binaryMode=true"} {
		t.Run(target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := get(t, target)
			// Режим ответа решает обвязка (route) и кладёт в request.binary.
			// Запрос, собранный здесь вручную, несёт тот же признак, иначе
			// подслучай binaryMode=true проверял бы текстовую ветку и пропустил
			// бы мутанта X19-lastid-by-order.
			q := searchParams(r)
			rq := &request{http: r, query: q, binary: binaryMode(q), log: discardLogger()}
			err := h.server.writeMessages(rec, rq,
				[]*pb.OutgoingMessage{
					{Id: newer.Bytes(), Body: `{"n":2}`},
					{Id: older.Bytes(), Body: `{"n":1}`},
				})

			require.NoErrorf(t, err, "запись ответа в рекордер не должна отказывать")
			assert.Equalf(t, newer.String(), rec.Header().Get("Last-Message-Id"),
				"курсор обязан быть верхней границей отданного, а не идентификатором последнего элемента")
		})
	}
}

// Значение mid, не прошедшее регулярку оригинала, считается отсутствием
// курсора: оригинал кладёт null и обслуживает запрос как обычный long-poll
// «нового клиента» (site/content/docs/compatibility/requests.md §2.1).
func TestSubscribeTreatsInvalidCursorAsAbsent(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	for _, bad := range []string{"", "not-a-number", "123", last.String() + "0", "abcdefabcdefabcdefabcdefab"} {
		t.Run(bad, func(t *testing.T) {
			resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+bad)))
			defer func() { require.NoError(t, resp.Body.Close()) }()

			assert.Equalf(t, http.StatusNotModified, resp.StatusCode,
				"невалидный mid=%q обязан обслуживаться как запрос без курсора, а не отказом", bad)
			assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
				"без курсора по таймауту отдаётся реальный последний идентификатор канала")
		})
	}
}

// --- бинарный режим подписки (FR-21) ---

// Живое сообщение в binaryMode=true уходит кадром ResponseBatch с
// application/octet-stream — вместо легаси-текста (site/content/docs/compatibility/requests.md §2.3,
// вектор стенда binary_mode.py).
func TestSubscribeAnswersBinaryBatch(t *testing.T) {
	h := newFullHarness(t)
	done := h.subscriberRaw(t, channelID(t, chanPrivate), "binaryMode=true")

	mid := h.publish(t, chanPrivate, `{"n":1}`, 3600)

	resp := <-done
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "ответ с данными — 200")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"бинарный ответ подписки объявляется application/octet-stream")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"),
		"разрешающий заголовок CORS стоит на каждом ответе, включая бинарный")
	assert.Equalf(t, mid.String(), resp.Header.Get("Last-Message-Id"),
		"курсор следующего запроса уходит и в бинарном режиме")

	msgs := messagesOf(t, batchOf(t, resp))
	require.Lenf(t, msgs, 1, "живому подписчику уходит ровно одно сообщение")
	assert.Equalf(t, `{"n":1}`, msgs[0].GetBody(), "тело сообщения доходит как есть")
	assert.Lenf(t, msgs[0].GetId(), 13, "идентификатор сообщения — 13 сырых байт, не hex-строка")
}

// Докачка нескольких сообщений идёт одним Response со всеми сообщениями, как
// собирает её оригинал (application.js:150-158), а не Response на сообщение.
// С одним сообщением эти формы неразличимы, поэтому докачка здесь из двух.
func TestBinaryCatchUpPacksEveryMessageInOneResponse(t *testing.T) {
	h := newFullHarness(t)
	cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)
	h.publish(t, chanPrivate, `{"n":1}`, 3600)
	last := h.publish(t, chanPrivate, `{"n":2}`, 3600)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "binaryMode=true", "mid="+cursor.String())))

	require.Equalf(t, http.StatusOK, resp.StatusCode, "докачка отвечает немедленно")
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
		"курсор ответа — наибольший отданный идентификатор")
	msgs := messagesOf(t, batchOf(t, resp))
	assert.Equalf(t, []string{`{"n":1}`, `{"n":2}`}, messageBodies(msgs),
		"докачка отдаёт всё, что строго позже курсора, одним ответом")
}

// Таймаут ожидания от режима не зависит: 304 с пустым телом и литеральным
// Expires уходит одинаково (site/content/docs/compatibility/requests.md §2.3).
func TestSubscribeTimeoutIsIndependentOfMode(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "binaryMode=true")))

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "по таймауту уходит 304 и в бинарном режиме")
	assert.Emptyf(t, body(t, resp), "тело ответа по таймауту пустое")
	assert.Equalf(t, expiresLiteral, resp.Header.Get("Expires"), "литерал Expires не зависит от режима")
}

// Режим включает только строгое binaryMode=true: любое другое значение (True,
// TRUE, 1, false, пустое) равно отсутствию параметра (site/content/docs/compatibility/requests.md
// §2.1).
func TestSubscribeBinaryModeIsStrictlyTrue(t *testing.T) {
	for _, value := range []string{"True", "TRUE", "1", "false", ""} {
		t.Run("binaryMode="+value, func(t *testing.T) {
			h := newFullHarness(t)
			cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)
			h.publish(t, chanPrivate, `{"n":1}`, 3600)

			resp := h.do(get(t, subscribeTarget(t, chanPrivate, "binaryMode="+value, "mid="+cursor.String())))

			assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
				"значение %q не включает бинарный режим", value)
			assert.Equalf(t, []string{`{"n":1}`}, bodies(frames(t, resp)),
				"ответ обязан остаться легаси-текстом при binaryMode=%q", value)
		})
	}
}

// --- приёмочный вектор стенда ---

// Идентификаторы каналов вектора стенда: md5("binary-test") и
// md5("binary-test-pub") — те же, что в binary_mode.py.
const (
	labPrivate = "e52627c4bc20cc27dee38c86a25c4c9c"
	labPublic  = "ed15ea904025f790b37040b80616fa21"
)

// wireField — поле, разобранное прямо из байт провода: номер тега и способ
// кодирования, а не то, что о них думает сгенерированная схема.
type wireField struct {
	typ   protowire.Type
	bytes []byte
	num   uint64
}

// wireFields разбирает одно сообщение protobuf вручную: номера тегов и wire
// type берутся из байт провода. Разбор через сгенерированный pb сверял бы
// схему саму с собой, и подмена fixed32 на varint у поля created прошла бы
// незамеченной (site/content/docs/compatibility/formats.md §7.1, ADR-0013).
func wireFields(t *testing.T, raw []byte) map[protowire.Number]wireField {
	t.Helper()
	out := map[protowire.Number]wireField{}
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		require.Positivef(t, n, "тег поля обязан разбираться")
		raw = raw[n:]

		switch typ {
		case protowire.VarintType:
			v, n := protowire.ConsumeVarint(raw)
			require.Positivef(t, n, "значение varint поля %d обязано разбираться", num)
			out[num], raw = wireField{typ: typ, num: v}, raw[n:]
		case protowire.Fixed32Type:
			v, n := protowire.ConsumeFixed32(raw)
			require.Positivef(t, n, "значение fixed32 поля %d обязано разбираться", num)
			out[num], raw = wireField{typ: typ, num: uint64(v)}, raw[n:]
		case protowire.BytesType:
			v, n := protowire.ConsumeBytes(raw)
			require.Positivef(t, n, "значение поля %d обязано разбираться", num)
			out[num], raw = wireField{typ: typ, bytes: v}, raw[n:]
		default:
			t.Fatalf("поле %d пришло с неожиданным wire type %d", num, typ)
		}
	}
	return out
}

// Вектор стенда (binary_mode.py): подписка binaryMode=true на пару
// private:public, публикация текстом на /pub/ с message-expiry: 600. Сценарий
// и утверждения повторены дословно, а ответ разбирается по байтам провода
// (site/content/docs/compatibility/evidence.md §11.1).
func TestBinaryResponseMatchesLabVector(t *testing.T) {
	const probe = `{"module_id":"main","command":"binary_probe"}`
	h := newFullHarness(t)
	done := h.subscriberRaw(t, channelPair(t, labPrivate, labPublic), "binaryMode=true")

	r := post(t, publishTarget(labPrivate), probe)
	r.Header.Set("Message-Expiry", "600")
	require.NoError(t, h.do(r).Body.Close())

	resp := <-done
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "HTTP 200")
	assert.Equalf(t, "application/octet-stream", resp.Header.Get("Content-Type"),
		"Content-Type: application/octet-stream")

	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")
	require.NoError(t, resp.Body.Close())
	assert.NotContainsf(t, string(raw), protocol.LegacyBegin, "тело не в легаси-формате")

	batch := wireFields(t, raw)
	require.Containsf(t, batch, protowire.Number(1), "ResponseBatch.responses — тег 1")
	response := wireFields(t, batch[1].bytes)
	require.Containsf(t, response, protowire.Number(1), "Response.outgoingMessages — тег 1")
	omr := wireFields(t, response[1].bytes)
	require.Containsf(t, omr, protowire.Number(1), "OutgoingMessagesResponse.messages — тег 1")
	msg := wireFields(t, omr[1].bytes)

	require.Containsf(t, msg, protowire.Number(1), "OutgoingMessage.id — тег 1")
	assert.Lenf(t, msg[1].bytes, 13, "OutgoingMessage.id — ровно 13 байт")
	idHex := hex.EncodeToString(msg[1].bytes)
	assert.Lenf(t, idHex, 26, "id — 26 hex-символов")
	assert.Regexpf(t, `^[0-9]{26}$`, idHex, "все 26 символов id — десятичные цифры")

	assert.Equalf(t, probe, string(msg[2].bytes), "OutgoingMessage.body равен опубликованному телу")
	assert.Equalf(t, uint64(600), msg[3].num, "OutgoingMessage.expiry — тег 3, значение из заголовка")

	require.Containsf(t, msg, protowire.Number(4), "OutgoingMessage.created — тег 4")
	assert.Equalf(t, protowire.Fixed32Type, msg[4].typ,
		"created закодирован как fixed32, а не varint: подмена типа ломает PHP- и JS-клиентов")
	assert.Greaterf(t, msg[4].num, uint64(1_700_000_000), "created похож на unix-секунды")
	assert.Lessf(t, msg[4].num, uint64(4_000_000_000), "created похож на unix-секунды")

	sender := wireFields(t, msg[5].bytes)
	assert.Equalf(t, uint64(2), sender[1].num, "Sender.type = BACKEND (2) для публикации через /pub/")
}
