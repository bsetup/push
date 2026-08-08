package transport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// body читает и закрывает тело ответа.
func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")
	require.NoError(t, resp.Body.Close())
	return string(raw)
}

// frames разбирает легаси-поток ответа: ассершны сравнивают выжимку — тела и
// идентификаторы, — а не байты целиком.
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

func optionsRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, target, nil)
	r.RemoteAddr = "203.0.113.7:5555"
	return r
}

// --- CORS ---

// CORS-preflight обслуживается только на маршруте подписки и отвечает 200 с
// полным набором заголовков дословно (FR-19, docs/compatibility.md §2.3).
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

// На pub, rest и stat правило CORS не распространяется: OPTIONS там —
// обычный метод маршрута (docs/compatibility.md §2.3).
func TestOptionsOnOtherRoutesIsNotPreflight(t *testing.T) {
	h := newFullHarness(t)

	for _, path := range []string{"/bitrix/pub/", "/bitrix/rest/", "/server-stat/"} {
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

// Таймаут ожидания принадлежит внешнему контракту и равен ровно сорока
// секундам (FR-13, docs/compatibility.md §1.5). Тесты гоняют его укороченным —
// саму величину проверяет это утверждение.
func TestDefaultPollTimeoutIsFortySeconds(t *testing.T) {
	assert.Equalf(t, 40*time.Second, defaultPollTimeout,
		"таймаут long-polling без курсора зашит контрактом и настройки не имеет")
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
	assert.Equalf(t, "", resp.Header.Get("Last-Message-Id"),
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
// канала (FR-13): именно с него клиент продолжит докачку следующим запросом.
func TestSubscribeTimeoutCarriesRealLastMessageID(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate)))
	defer func() { require.NoError(t, resp.Body.Close()) }()

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "накопленное без курсора не отдаётся: клиент подписался «с нуля»")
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

// Пустая выборка по курсору — не повод отвечать немедленно: соединение висит
// как обычный long-poll и по таймауту возвращает переданный курсор, не
// обращаясь к хранилищу (FR-14).
func TestSubscribeWithEmptyBacklogWaitsAndEchoesCursor(t *testing.T) {
	h := newFullHarness(t)
	h.publish(t, chanPrivate, `{"n":1}`, 60)
	// Курсор заведомо больше любого выданного: докачка пуста, а реальный
	// последний идентификатор канала с ним не совпадает — значит по значению
	// заголовка видно, ходили в хранилище или нет.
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
// (docs/compatibility.md §1.5 п.3).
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

// Отказ маршрута подписки тоже несёт Access-Control-Expose-Headers: контракт
// задаёт заголовок на ответы sub без оговорок (docs/compatibility.md §2.3), а
// без него клиентский JS не увидит курсора и на успешных ответах — заголовок
// ставится один раз на весь маршрут.
func TestSubscribeErrorCarriesExposeHeaders(t *testing.T) {
	h := newFullHarness(t)

	resp := h.do(get(t, "/bitrix/sub/"))

	require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "запрос без CHANNEL_ID отвергается")
	assert.Equalf(t, "Last-Message-Id", resp.Header.Get("Access-Control-Expose-Headers"),
		"заголовок принадлежит всем ответам маршрута подписки, включая отказы")
	require.NoError(t, resp.Body.Close())
}

// Остановка процесса доходит до припаркованного опроса отменой контекста, но
// ответ 304 при этом реально уезжает клиенту — и обязан нести настоящий курсор.
// Пустой заголовок заставил бы клиента переподключиться «с нуля» и потерять всё,
// что опубликовано до его возвращения (FR-13).
func TestSubscribeOnCancelledContextStillCarriesLastMessageID(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	ctx, cancel := context.WithCancel(t.Context())
	r := get(t, subscribeTarget(t, chanPrivate)).WithContext(ctx)
	cancel()

	resp := h.do(r)

	assert.Equalf(t, http.StatusNotModified, resp.StatusCode, "прерванный опрос отвечает 304, как по таймауту")
	assert.Equalf(t, last.String(), resp.Header.Get("Last-Message-Id"),
		"курсор обязан быть настоящим и на ответе вдогонку остановке")
	require.NoError(t, resp.Body.Close())
}

// Завершившийся запрос снимает соединение с учёта: иначе реестр рос бы на
// каждом опросе клиента, а их у long-polling по одному на сорок секунд.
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
		"не по грамматике":     "/bitrix/sub/?CHANNEL_ID=мусор",
		"верхний регистр":      "/bitrix/sub/?CHANNEL_ID=AA000000000000000000000000000001." + signPrivate(t, chanPrivate),
		"подпись не сошлась":   "/bitrix/sub/?CHANNEL_ID=" + chanPrivate + "." + signPrivate(t, chanOther),
		"подписи нет вовсе":    "/bitrix/sub/?CHANNEL_ID=" + chanPrivate,
		"обрыв одного из двух": "/bitrix/sub/?CHANNEL_ID=" + channelID(t, chanPrivate) + "/мусор",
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

// Last-Message-Id — наибольший mid ответа, а не последний по порядку
// следования. Идентификатор выдаётся до рассылки, поэтому порядок буфера
// соединения может разойтись с порядком mid, а курсор обязан быть верхней
// границей отданного: иначе следующий запрос докачает уже полученное.
// Естественным путём неупорядоченный список сюда сегодня не приходит — Since
// отдаёт по возрастанию, а живая доставка не более одного сообщения, — поэтому
// правило проверяется прямым вызовом.
func TestLastMessageIDIsMaximumNotLastInOrder(t *testing.T) {
	h := newFullHarness(t)
	older, err := protocol.NewMessageID(time.Unix(1786000000, 0), 1)
	require.NoErrorf(t, err, "идентификатор обязан собираться")
	newer, err := protocol.NewMessageID(time.Unix(1786000000, 0), 2)
	require.NoErrorf(t, err, "идентификатор обязан собираться")

	rec := httptest.NewRecorder()
	h.server.writeMessages(rec, &request{http: get(t, "/bitrix/sub/"), log: discardLogger()},
		[]*pb.OutgoingMessage{
			{Id: newer.Bytes(), Body: `{"n":2}`},
			{Id: older.Bytes(), Body: `{"n":1}`},
		})

	assert.Equalf(t, newer.String(), rec.Header().Get("Last-Message-Id"),
		"курсор обязан быть верхней границей отданного, а не идентификатором последнего элемента")
}

// Значение mid, не прошедшее регулярку оригинала, — это отсутствие курсора, а
// не ошибка запроса: оригинал кладёт null и обслуживает запрос как обычный
// long-poll «нового клиента» (docs/compatibility.md §2.1).
func TestSubscribeTreatsInvalidCursorAsAbsent(t *testing.T) {
	h := newFullHarness(t)
	last := h.publish(t, chanPrivate, `{"n":1}`, 60)

	for _, bad := range []string{"", "не-число", "123", last.String() + "0", "abcdefabcdefabcdefabcdefab"} {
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
