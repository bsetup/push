package transport

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonCanonicalTargets — пути, которые nginx нормализует перед выбором location,
// а роутер видел бы сырыми. Первые три — обходы границы доверия: так запрос
// на открытый наружу /bitrix/rest/ доходил бы до доверенного /bitrix/pub/.
var nonCanonicalTargets = []string{
	"/bitrix/pub/../rest/",
	"/bitrix/pub/%2e%2e/rest/",
	"/bitrix/pub//../../bitrix/rest/",
	"/bitrix/pub/%2E%2E/rest/",
	"//bitrix/pub/",
	"/bitrix/pub/./",
	"/bitrix/pub/..",
	"/bitrix/pub%2F",
	`/bitrix/pub/..\rest/`,
}

// Неканонический request-target отвергается до сопоставления маршрута
// (ADR-0033): 400 c тем же Content-Type и CORS, что у 404, и с пустым телом —
// это транспортный отказ, а не прикладной код. Доверенный обработчик до такого
// запроса не доходит вовсе: публикация в приватный канал без подписи, которую
// раньше принимал /bitrix/pub/, не появляется в истории канала.
func TestNonCanonicalTargetIsRejectedBeforeRouting(t *testing.T) {
	for _, path := range nonCanonicalTargets {
		t.Run(path, func(t *testing.T) {
			h := newFullHarness(t)
			cursor := h.publish(t, chanPrivate, `{"n":0}`, 3600)

			r := post(t, path+"?CHANNEL_ID="+chanPrivate, `{"n":1}`)
			r.Header.Set("Message-Expiry", "3600")
			resp := h.do(r)

			assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "путь %q обязан отвергаться", path)
			assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "отказ уходит text/plain")
			assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит и на этом отказе")
			assert.Emptyf(t, body(t, resp), "тело транспортного отказа пустое")
			assert.Emptyf(t, h.catchUp(t, chanPrivate, cursor),
				"запрос на %q не должен публиковать в доверенном обработчике", path)
		})
	}
}

// Проверяется только путь — часть до первого «?». В query законно бывают и
// «%2F», и «%3A» от encodeURIComponent клиента pull.js, а PHP пишет «/» в
// CHANNEL_ID как есть; ни то ни другое не отказ.
func TestQueryIsNotCheckedForCanonicalForm(t *testing.T) {
	h := newFullHarness(t)

	pull := h.do(get(t, "/bitrix/sub/?CHANNEL_ID="+channelID(t, chanPrivate)+"%2F"+channelID(t, chanOther)+
		"&revision=19&x=..%2F..//%5C"))
	assert.Equalf(t, http.StatusNotModified, status(t, pull), "URL pull.js обслуживается long-polling'ом")

	php := post(t, "/bitrix/pub/?CHANNEL_ID="+chanPrivate+"/"+chanOther, `{"n":1}`)
	assert.Equalf(t, http.StatusOK, status(t, h.do(php)), "URL публикации PHP принимается")
}

// CORS-preflight тоже отвечает отказом, а не разрешением: preflight на путь,
// который роутер не обслужит, разрешать нечего. Ответ несёт CORS-заголовок —
// иначе браузер увидел бы немую сетевую ошибку вместо статуса.
func TestPreflightOnNonCanonicalTargetIsRejected(t *testing.T) {
	h := newFullHarness(t)
	r := get(t, "/bitrix/sub/../sub/")
	r.Method = http.MethodOptions

	resp := h.do(r)

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "preflight на неканонический путь отвергается")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "CORS-заголовок стоит и на отказе")
	assert.Emptyf(t, resp.Header.Get("Access-Control-Allow-Methods"), "разрешения preflight на отказе нет")
}

// Request-target не в форме пути — absolute-form и authority-form — тоже
// отказ: префикс маршрута с такой формой не совпадёт никогда, а прокси прочтёт
// её как путь. «OPTIONS *» — единственная законная форма без пути, и она идёт
// дальше: маршрута у неё нет, ответ — обычный 404.
func TestTargetOutsideOriginFormIsRejected(t *testing.T) {
	h := newFullHarness(t)

	absolute := post(t, "http://portal.example/bitrix/pub/?CHANNEL_ID="+chanPrivate, `{"n":1}`)
	assert.Equalf(t, http.StatusBadRequest, status(t, h.do(absolute)), "absolute-form отвергается")

	star := get(t, "*")
	star.Method = http.MethodOptions
	assert.Equalf(t, http.StatusNotFound, status(t, h.do(star)), "OPTIONS * не отказ, а запрос без маршрута")

	getStar := get(t, "*")
	assert.Equalf(t, http.StatusBadRequest, status(t, h.do(getStar)), "«*» законен только у OPTIONS")
}

// Отказ виден эксплуатанту: запись в лог с request_id, причиной и путём и
// счётчик метрики (NFR-13) — сканер, перебирающий обходы, заметен на графике.
func TestNonCanonicalTargetIsLoggedAndCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	resp := h.do(post(t, "/bitrix/pub/../rest/", ""))
	require.Equalf(t, http.StatusBadRequest, status(t, resp), "путь с «..» отвергается")

	rec, found := h.logs.find("неканонический путь запроса отклонён")
	require.Truef(t, found, "отказ обязан оставлять запись в логе, лог: %v", h.logs.all())
	assert.Equalf(t, "/bitrix/pub/../rest/", rec["path"], "запись называет путь")
	assert.NotEmptyf(t, rec["request_id"], "запись несёт request_id (NFR-15): %v", rec)
	assert.Containsf(t, rec["reason"], "«..»", "запись называет причину: %v", rec)
	assert.Equalf(t, 1, spy.targets(), "отказ обязан считаться метрикой")
}

// WebSocket-апгрейд на неканонический путь получает сырой 400 — тот же ответ,
// которым библиотека ws оригинала отвечает на апгрейд мимо пути WebSocket
// (abortHandshake): «Bad Request» в text/html и закрытие соединения, без
// CORS-заголовка и без кода 40xx. Проверяется на живом слушателе: закрытие
// соединения рекордер не видит.
func TestUpgradeOnNonCanonicalTargetGetsRawBadRequest(t *testing.T) {
	h := newFullHarness(t)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoErrorf(t, err, "подключение к слушателю")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(conn, "GET /bitrix/subws/../subws/?CHANNEL_ID="+channelID(t, chanPrivate)+" HTTP/1.1\r\n"+
		"Host: portal.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	require.NoErrorf(t, err, "запрос апгрейда уходит")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "ответ на апгрейд читается")
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "апгрейд на неканонический путь отвергается")
	assert.Equalf(t, "Bad Request", string(raw), "тело — как у abortHandshake библиотеки ws")
	assert.Equalf(t, "text/html", resp.Header.Get("Content-Type"), "тип тела — как у abortHandshake")
	assert.Emptyf(t, resp.Header.Get("Access-Control-Allow-Origin"), "сырой отказ рукопожатия без CORS")
	assert.Truef(t, resp.Close, "сервер закрывает соединение после отказа рукопожатия")
	_, err = conn.Read(make([]byte, 1))
	assert.ErrorIsf(t, err, io.EOF, "соединение закрыто сервером")
}

// Сканер перебирает обходы потоком: журнал получает одну запись на окно
// прореживания, метрика — каждый отказ (тот же механизм, что у отказов
// протокола v5).
func TestNonCanonicalTargetRefusalsAreThinnedInLogButEachIsCounted(t *testing.T) {
	spy := &metricsSpy{}
	h := newFullHarness(t, withMetrics(spy))

	const requests = 20
	for i := range requests {
		resp := h.do(post(t, fmt.Sprintf("/bitrix/pub/%d/../rest/", i), ""))
		require.Equalf(t, http.StatusBadRequest, status(t, resp), "каждый неканонический путь отвергается")
	}

	assert.Equalf(t, 1, h.logs.count("неканонический путь запроса отклонён"),
		"%d отказов подряд обязаны дать одну запись в журнале, лог: %v", requests, h.logs.all())
	assert.Equalf(t, requests, spy.targets(), "метрика обязана считать каждый отказ")
}

// Request-target в absolute-form или authority-form несёт в userinfo
// Basic-секрет — «http://portal-a:<секрет>@127.0.0.1:890/…» шлёт клиент,
// который ходит к серверу как к прокси. Такой запрос отвергается до маршрута, и
// отказ записывается, но путь в записи — без userinfo: секрет не попадает в
// журнал ни в записи неканонического пути, ни в записи разборщика (NFR-22).
// Проверяется на живом слушателе: request-target разбирает сам net/http.
func TestRefusalRecordsOmitUserinfoOfTarget(t *testing.T) {
	const (
		targetRefused = "неканонический путь запроса отклонён"
		parserRefused = "запрос отклонён: разборщик Node его не принял бы"
	)
	userinfo := "portal-a:" + secretA + "@"
	cases := []struct {
		name, line, msg, path, answer string
	}{
		{"absolute-form", "POST http://" + userinfo + "127.0.0.1:890/bitrix/pub/?CHANNEL_ID=x",
			targetRefused, "http://127.0.0.1:890/bitrix/pub/", "HTTP/1.1 400 "},
		{"authority-form", "POST " + userinfo + "127.0.0.1:890/bitrix/pub/",
			targetRefused, "127.0.0.1:890/bitrix/pub/", "HTTP/1.1 400 "},
		{"строчный метод", "post http://" + userinfo + "127.0.0.1:890/bitrix/pub/",
			parserRefused, "http://127.0.0.1:890/bitrix/pub/", "HTTP/1.1 400 "},
		{"CONNECT", "CONNECT " + userinfo + "127.0.0.1:890", parserRefused, "127.0.0.1:890", ""},
		{"authority-form без пути", "POST " + userinfo + "127.0.0.1:890",
			targetRefused, "127.0.0.1:890", "HTTP/1.1 400 "},
		// «@» после авторитета — часть пути, не конец userinfo: путь и хост
		// остаются в записи.
		{"@ в пути", "POST http://127.0.0.1:890/p@x", targetRefused, "http://127.0.0.1:890/p@x", "HTTP/1.1 400 "},
		{"userinfo и @ в пути", "POST http://" + userinfo + "127.0.0.1:890/p@x",
			targetRefused, "http://127.0.0.1:890/p@x", "HTTP/1.1 400 "},
		{"authority-form и @ в пути", "POST " + userinfo + "127.0.0.1:890/p@x",
			targetRefused, "127.0.0.1:890/p@x", "HTTP/1.1 400 "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFullHarness(t)
			conn := rawConn(t, h.handler)
			_, err := io.WriteString(conn, c.line+" HTTP/1.1\r\nHost: 127.0.0.1:890\r\n"+
				"Connection: close\r\nContent-Length: 0\r\n\r\n")
			require.NoErrorf(t, err, "запрос %q уходит", c.line)
			raw, err := io.ReadAll(conn)
			require.NoErrorf(t, err, "соединение закрывается сервером после отказа")
			require.Truef(t, strings.HasPrefix(string(raw), c.answer) && (c.answer != "" || len(raw) == 0),
				"на %q ответ начинается с %q: %q", c.line, c.answer, raw)

			rec, found := h.logs.find(c.msg)
			require.Truef(t, found, "отказ обязан оставлять запись %q, лог: %v", c.msg, h.logs.all())
			assert.Equalf(t, c.path, rec["path"], "запись называет путь без userinfo: %v", rec)
			assert.NotContainsf(t, fmt.Sprint(h.logs.all()), secretA, "Basic-секрет не попадает в журнал (NFR-22)")
		})
	}
}

func (m *metricsSpy) targets() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.target
}
