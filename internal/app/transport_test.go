package app

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// bitrixEnvConfig собирает конфигурацию пакета с фрагментом bitrix-env в
// conf.d так же, как это сделает сервер на машине bitrix-env:
// /etc/bsetup-pushd/config.toml пакета, conf.d/bitrix-env.toml из образцов и
// tenants.d/default.toml с порталом default. Ключ портала — переменной
// окружения, подставленной явно, а не прочитанной из процесса.
func bitrixEnvConfig(t *testing.T) config.Config {
	t.Helper()
	read := func(parts ...string) []byte {
		body, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
		require.NoErrorf(t, err, "файл поставки %s", filepath.Join(parts...))
		return body
	}
	fsys := fstest.MapFS{
		"etc/bsetup-pushd/config.toml":            {Data: read("build", "package", "config", "config.toml")},
		"etc/bsetup-pushd/conf.d/bitrix-env.toml": {Data: read("configs", "conf.d", "bitrix-env.toml")},
		"etc/bsetup-pushd/tenants.d/default.toml": {Data: []byte("[[tenant]]\nid = \"default\"\n")},
	}

	cfg, _, err := config.LoadFS(fsys, "etc/bsetup-pushd/config.toml", func(name string) (string, bool) {
		if name == "BSPUSH_TENANT_DEFAULT_KEY" {
			return "ключ подписи портала", true
		}
		return "", false
	}, nil)
	require.NoErrorf(t, err, "конфигурация пакета с фрагментом bitrix-env обязана быть валидной (FR-46)")
	return cfg
}

// Фрагмент bitrix-env поднимает ровно восемь слушателей на портах оригинала:
// шесть под подписку и два под публикацию и rest, — все на WS_HOST
// оригинала, по умолчанию 127.0.0.1 (FR-46, docs/compatibility.md §1.1).
func TestBitrixEnvFragmentDeclaresEightListeners(t *testing.T) {
	cfg := bitrixEnvConfig(t)

	got := map[string][]string{}
	for _, l := range cfg.Listeners {
		got[l.Address] = l.Routes
	}

	sub := []string{config.RouteSub}
	pub := []string{config.RoutePub, config.RouteRest}
	assert.Equalf(t, map[string][]string{
		"127.0.0.1:8010": sub, "127.0.0.1:8011": sub, "127.0.0.1:8012": sub,
		"127.0.0.1:8013": sub, "127.0.0.1:8014": sub, "127.0.0.1:8015": sub,
		"127.0.0.1:9010": pub, "127.0.0.1:9011": pub,
	}, got, "топология портов фрагмента bitrix-env принадлежит контракту развёртывания")
}

// Та же конфигурация, поднятая по-настоящему: на sub-слушателях недоступны pub и
// rest, а на pub-слушателях — sub (FR-46). Адреса подменяются свободными
// портами: занимать 8010–9011 на машине разработчика тест не вправе, а
// проверяемое свойство — набор маршрутов на слушателе, а не номер порта.
func TestRunServesBitrixEnvRoutesPerListener(t *testing.T) {
	cfg := bitrixEnvConfig(t)
	for i := range cfg.Listeners {
		cfg.Listeners[i].Address = "127.0.0.1:0"
	}
	cfg.Store = config.Driver{Name: config.DriverSQLite, DSN: filepath.Join(t.TempDir(), "store.db")}

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	listeners := logRecords(t, out.String(), "слушатель поднят")
	require.Lenf(t, listeners, 8, "фрагмент bitrix-env обязан поднять восемь слушателей, лог: %q", out.String())

	for _, rec := range listeners {
		address, _ := rec["address"].(string)
		routes := stringsOf(rec["routes"])
		t.Run(strings.Join(routes, "+"), func(t *testing.T) {
			// Метод значим: он входит в ключ роутера, и чужой метод дал бы
			// 404 независимо от набора маршрутов слушателя.
			for _, p := range []struct{ path, route, method string }{
				{"/bitrix/sub/", config.RouteSub, http.MethodGet},
				{"/bitrix/subws/", config.RouteSub, http.MethodGet},
				{"/bitrix/pub/", config.RoutePub, http.MethodGet},
				{"/bitrix/rest/", config.RouteRest, http.MethodPost},
			} {
				code := probe(t, p.method, "http://"+address+p.path)
				if contains(routes, p.route) {
					assert.NotEqualf(t, http.StatusNotFound, code,
						"маршрут %s включён на слушателе %s и обязан обслуживаться", p.route, address)
					continue
				}
				assert.Equalf(t, http.StatusNotFound, code,
					"маршрут %s на слушателе %s не включён и обязан отвечать 404", p.route, address)
			}
		})
	}

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Та же конфигурация на своих настоящих портах: критерий шага говорит именно про
// 8010–8012 и 9010–9011 (FR-46). Порты выше 1024 и прав не требуют, но занять
// их на машине разработчика может кто угодно — тогда случай пропускается, а не
// падает: проверяемое утверждение о фрагменте от занятости чужого порта не
// меняется.
func TestRunBindsBitrixEnvFragmentPorts(t *testing.T) {
	cfg := bitrixEnvConfig(t)
	cfg.Store = config.Driver{Name: config.DriverSQLite, DSN: filepath.Join(t.TempDir(), "store.db")}

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()

	var startErr error
	started := false
	require.Eventuallyf(t, func() bool {
		select {
		case startErr = <-done:
			return true
		default:
		}
		started = strings.Contains(out.String(), "процесс запущен")
		return started
	}, 5*time.Second, 10*time.Millisecond, "Run обязан либо запуститься, либо отказать")

	if !started {
		require.Errorf(t, startErr, "Run завершился без ошибки, не дойдя до обслуживания")
		if strings.Contains(startErr.Error(), "address already in use") {
			t.Skipf("порты фрагмента bitrix-env заняты на этой машине: %v", startErr)
		}
		t.Fatalf("Run отказал на фрагменте bitrix-env: %v", startErr)
	}

	for _, port := range []string{"8010", "8011", "8012"} {
		assert.NotEqualf(t, http.StatusNotFound, probe(t, http.MethodGet, "http://127.0.0.1:"+port+"/bitrix/sub/"),
			"порт %s фрагмента обслуживает подписку", port)
		assert.Equalf(t, http.StatusNotFound, probe(t, http.MethodGet, "http://127.0.0.1:"+port+"/bitrix/pub/"),
			"на порту %s публикация недоступна", port)
	}
	for _, port := range []string{"9010", "9011"} {
		assert.NotEqualf(t, http.StatusNotFound, probe(t, http.MethodGet, "http://127.0.0.1:"+port+"/bitrix/pub/"),
			"порт %s фрагмента обслуживает публикацию", port)
		assert.Equalf(t, http.StatusNotFound, probe(t, http.MethodGet, "http://127.0.0.1:"+port+"/bitrix/sub/"),
			"на порту %s подписка недоступна", port)
	}

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Припаркованный long-poll держит соединение до сорока секунд — дольше
// server.shutdown_timeout. Остановка обязана укладываться в свой таймаут:
// контекст запросов отменяется до Shutdown, и опрос отвечает немедленно.
func TestRunStopsWhileLongPollIsParked(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	// Таймаут остановки заметно короче сорока секунд опроса: без отмены
	// контекста запросов Shutdown упрётся именно в него. Пауза перед закрытием
	// укорочена по той же причине: проверяется, что опрос не задерживает
	// остановку, а не длительность самой паузы (ADR-0007).
	cfg.Server.ShutdownTimeout = config.Duration(2 * time.Second)
	cfg.Server.ShutdownDelay = config.Duration(100 * time.Millisecond)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	// Подписка без CHANNEL_ID отвечает сразу, поэтому опрос идёт с настоящим
	// каналом: он и паркуется на сорок секунд.
	client := testClient(t)
	sent := make(chan struct{})
	poll := make(chan int, 1)
	pollErr := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, "http://"+address+"/bitrix/sub/?CHANNEL_ID="+parkedChannel, nil)
		if err != nil {
			pollErr <- err
			return
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) { close(sent) },
		}))
		resp, err := client.Do(req)
		if err != nil {
			pollErr <- err
			return
		}
		_ = resp.Body.Close()
		poll <- resp.StatusCode
	}()

	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		t.Fatal("запрос long-polling не ушёл на сервер за три секунды")
	}
	// Ожидание — это и утверждение, и точка синхронизации: опрос обязан
	// парковаться, а не отвечать сразу (FR-13), и к моменту остановки он должен
	// быть у сервера, иначе тест проверял бы обрыв неустановленного соединения.
	require.Neverf(t, func() bool { return len(poll) > 0 || len(pollErr) > 0 },
		300*time.Millisecond, 20*time.Millisecond, "long-poll обязан ждать, а не отвечать немедленно")

	started := time.Now()
	cancel()
	require.NoError(t, waitDone(t, done))

	assert.Lessf(t, time.Since(started), 2*time.Second,
		"остановка обязана укладываться в server.shutdown_timeout, а не ждать сорок секунд опроса")
	assert.NotContainsf(t, out.String(), "слушатель не остановился в отведённый таймаут",
		"припаркованный long-poll не должен задерживать остановку, лог: %q", out.String())

	select {
	case code := <-poll:
		// Припаркованный опрос узнаёт об остановке тем же
		// предупреждением, что и WebSocket: SERVER_RESTART для него — обычное
		// сообщение, и ответ на него 200, а не 304 (ADR-0007, §10).
		assert.Equalf(t, http.StatusOK, code, "прерванный остановкой опрос обязан получить предупреждение")
	case err := <-pollErr:
		t.Fatalf("припаркованный опрос обязан быть обслужен, а не оборван: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("ответ на припаркованный опрос не пришёл за три секунды после остановки")
	}
}

// Пустой ключ подписи и ни одного арендатора — отказ при старте, а не
// случайный ключ в памяти (ADR-0006, ADR-0067, NFR-18). Реестр арендаторов
// загружается до открытия портов именно ради этого: конфигурацию, собранную
// мимо валидатора, он отвергает так же.
func TestRunFailsWithoutSigningKey(t *testing.T) {
	for name, c := range map[string]struct {
		tenants []config.Tenant
		want    string
	}{
		"пустой ключ арендатора": {[]config.Tenant{{ID: "default", Enabled: true}}, "ключ подписи пуст"},
		"ни одного арендатора":   {nil, "ни один источник не дал арендатора"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := runConfig(t, "127.0.0.1:0")
			cfg.TenantList = c.tenants

			err := runWithin(t, cfg)

			require.Errorf(t, err, "конфигурация без ключа подписи обязана валить старт")
			assert.Containsf(t, err.Error(), c.want, "ошибка обязана называть причину: %v", err)
		})
	}
}

// parkedChannel — подписанный CHANNEL_ID для ключа «k» из runConfig: подпись
// схемы №1, HMAC-SHA1 от ASCII-записи идентификатора канала.
const parkedChannel = "aa000000000000000000000000000001.d9b23bd4fd20191425f35ac14f06d9d10e820be6"

// testClient — HTTP-клиент тестов пакета: свой транспорт без keep-alive, а не
// http.DefaultClient. Общий транспорт открывает соединение впрок, когда второй
// запрос приходит раньше, чем первый вернул своё в пул; неиспользованное, оно
// висит у сервера в состоянии StateNew, и http.Server.Shutdown ждёт такое до
// пяти секунд — ровно столько, сколько waitDone отводит на всю остановку. Без
// keep-alive соединение закрывается вместе с ответом, а пул закрывается ещё и
// на t.Cleanup — на случай, если тест забыл тело ответа.
func testClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// probe выполняет запрос заданным методом и возвращает статус ответа. Пул
// клиента закрывается до возврата: следующий шаг теста — часто остановка, и
// к ней у сервера не должно остаться ни одного соединения этого запроса.
func probe(t *testing.T, method, url string) int {
	t.Helper()
	client := testClient(t)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	require.NoErrorf(t, err, "запрос %s %s обязан собираться", method, url)
	resp, err := client.Do(req)
	require.NoErrorf(t, err, "слушатель обязан принимать запрос на %s", url)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// logRecords находит в json-логе все записи с данным msg.
func logRecords(t *testing.T, logText, msg string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "строка лога обязана быть JSON: %q", line)
		if rec["msg"] == msg {
			found = append(found, rec)
		}
	}
	return found
}

func stringsOf(value any) []string {
	raw, _ := value.([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// «OPTIONS *» доходит до роутера и получает его 404 — text/plain и разрешающий
// заголовок CORS, — как у оригинала: Node отдаёт такой запрос обработчику
// request, Router.match("OPTIONS", "*") не находит маршрута, и
// routing.processRequest отвечает 404 (routing.js:258-269). net/http по
// умолчанию перехватывает «OPTIONS *» своим обработчиком и отвечает 200, не
// показывая запрос роутеру; рекордер этого не видит — проверка на живом
// слушателе (ADR-0033).
func TestListenerAnswersOptionsStarWithRouterNotFound(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer func() { cancel(); _ = waitDone(t, done) }()
	waitStarted(t, out)
	listeners := logRecords(t, out.String(), "слушатель поднят")
	require.Lenf(t, listeners, 1, "слушатель один, лог: %q", out.String())
	address, _ := listeners[0]["address"].(string)

	conn, err := net.Dial("tcp", address)
	require.NoErrorf(t, err, "подключение к слушателю %s", address)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(conn, "OPTIONS * HTTP/1.1\r\nHost: portal.example\r\nConnection: close\r\n\r\n")
	require.NoErrorf(t, err, "запрос уходит")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoErrorf(t, err, "ответ читается")
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "OPTIONS * — запрос без маршрута, как у оригинала")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "ответ — 404 роутера, а не net/http")
	assert.Equalf(t, "*", resp.Header.Get("Access-Control-Allow-Origin"), "404 роутера несёт CORS")
}
