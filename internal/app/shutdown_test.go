package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// По сигналу остановки живой подписчик получает SERVER_RESTART, а следом кадр
// закрытия с кодом 1001 (FR-47, ADR-0007,
// site/content/docs/compatibility/websocket.md §10). Оригинал так не делает:
// он не обрабатывает SIGTERM.
func TestRunWarnsSubscriberAndClosesWithGoingAway(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	// Пауза между предупреждением и закрытием — та же, что в бою, только
	// короче: проверяется её наличие, а не длительность.
	cfg.Server.ShutdownDelay = config.Duration(200 * time.Millisecond)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	conn := dialSubscriber(t, out, listenerAddress(t, out))

	cancel()

	// Первый кадр — предупреждение об остановке: обычное сообщение в
	// легаси-текстовом формате, командой внутри тела (§10).
	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRead()
	_, frame, err := conn.Read(readCtx)
	require.NoErrorf(t, err, "перед закрытием подписчик обязан получить предупреждение")
	assert.Containsf(t, string(frame), "SERVER_RESTART",
		"предупреждение обязано нести команду SERVER_RESTART, получено %q", string(frame))
	assert.Containsf(t, string(frame), `"module_id":"pull"`,
		"команда принадлежит модулю pull — по нему её и разбирает клиент")

	// Следом — кадр закрытия: 1001 «сервер уходит», а не обрыв связи.
	_, _, err = conn.Read(readCtx)
	require.Errorf(t, err, "после паузы соединение обязано закрыться")
	var closeErr websocket.CloseError
	require.ErrorAsf(t, err, &closeErr, "закрытие обязано прийти кадром close, а не обрывом связи: %v", err)
	assert.Equalf(t, websocket.StatusGoingAway, closeErr.Code,
		"плановая остановка закрывает соединение кодом 1001")

	require.NoError(t, waitDone(t, done))
	assert.Containsf(t, out.String(), "SERVER_RESTART", "лог обязан фиксировать рассылку предупреждения: %q", out.String())
}

// Пауза shutdown_delay выдерживается между предупреждением и закрытием:
// клиентскому JS нужно время запланировать переподключение с разбросом
// (ADR-0007).
func TestRunHoldsShutdownDelayBetweenWarningAndClose(t *testing.T) {
	const delay = 700 * time.Millisecond
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.ShutdownDelay = config.Duration(delay)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	conn := dialSubscriber(t, out, listenerAddress(t, out))

	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRead()

	started := time.Now()
	cancel()
	_, _, err := conn.Read(readCtx)
	require.NoErrorf(t, err, "предупреждение обязано прийти")
	warned := time.Since(started)

	_, _, err = conn.Read(readCtx)
	require.Errorf(t, err, "соединение обязано закрыться")
	closed := time.Since(started)

	assert.Lessf(t, warned, delay, "предупреждение уходит до паузы, а не после неё")
	assert.GreaterOrEqualf(t, closed, delay,
		"закрытие обязано ждать паузу shutdown_delay: предупреждение без паузы бессмысленно")

	require.NoError(t, waitDone(t, done))
}

// Начатый запрос дожидается ответа, а новый после начала остановки не
// принимается: слушатель без маршрута pub закрывается первым шагом (FR-47,
// ADR-0042).
func TestRunRefusesNewRequestsWhileFinishingStartedOnes(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.ShutdownDelay = config.Duration(2 * time.Second)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	type answer struct {
		code int
		body string
	}
	client := testClient(t)
	poll := make(chan answer, 1)
	go func() {
		resp, err := client.Get("http://" + address + "/bitrix/sub/?CHANNEL_ID=" + parkedChannel)
		if err != nil {
			poll <- answer{}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		poll <- answer{code: resp.StatusCode, body: string(body)}
	}()

	// Опрос должен быть у процесса к началу остановки: иначе тест проверял бы
	// обрыв неустановленного соединения.
	require.Neverf(t, func() bool { return len(poll) > 0 }, 300*time.Millisecond, 20*time.Millisecond,
		"long-poll обязан парковаться, а не отвечать немедленно")

	cancel()

	// Пока идёт пауза shutdown_delay, слушатель уже закрыт: новое соединение
	// не устанавливается.
	require.Eventuallyf(t, func() bool {
		resp, err := client.Get("http://" + address + "/bitrix/sub/")
		if err != nil {
			return true
		}
		_ = resp.Body.Close()
		return false
	}, 2*time.Second, 20*time.Millisecond, "после начала остановки новые запросы приниматься не должны")

	require.NoError(t, waitDone(t, done))

	select {
	case got := <-poll:
		// Предупреждение доходит и до long-polling: для него SERVER_RESTART —
		// обычное сообщение, ради которого опрос и был припаркован (§10).
		assert.Equalf(t, http.StatusOK, got.code, "начатый опрос обязан быть дообслужен, а не оборван")
		assert.Containsf(t, got.body, "SERVER_RESTART",
			"припаркованный опрос обязан получить то же предупреждение, что и WebSocket, получено %q", got.body)
	case <-time.After(3 * time.Second):
		t.Fatal("ответ на начатый опрос не пришёл")
	}
}

// Последовательность остановки видна в логе целиком: по нему разбирают, на
// каком шаге процесс задержался (site/content/docs/deployment/monitoring.md).
func TestRunLogsShutdownSequence(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.ShutdownDelay = config.Duration(50 * time.Millisecond)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	log := out.String()
	order := []string{
		"остановка начата",
		"остановка: предупреждение SERVER_RESTART разослано",
		"остановка: соединения закрываются",
		"остановка завершена",
	}
	at := -1
	for _, msg := range order {
		next := strings.Index(log, msg)
		require.Greaterf(t, next, at, "запись %q обязана идти в логе после предыдущей, лог: %q", msg, log)
		at = next
	}
}

// Без подписчиков пауза shutdown_delay не выдерживается: предупреждать некого,
// а слушатели подписки к этому моменту закрыты. Перезапуск простаивающего
// процесса не стоит shutdown_delay (см. stopper.run).
func TestRunSkipsShutdownDelayWithoutSubscribers(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.ShutdownDelay = config.Duration(30 * time.Second)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	started := time.Now()
	cancel()
	require.NoError(t, waitDone(t, done))

	assert.Lessf(t, time.Since(started), 2*time.Second,
		"остановка без единого подписчика не должна выдерживать паузу, лог: %q", out.String())
}

// Порядок шагов остановки задан ADR-0007 и ADR-0042, поэтому проверяется
// прямо: слушатель без маршрута pub закрывается, подписчикам
// уходит предупреждение, выдерживается пауза, отменяется контекст запросов
// (слушатель pub до этого принимает), затем процесс ждёт сессии, конвейеры
// публикаций и фоновые циклы, снимает запись процесса и закрывает драйверы.
//
// Тест идёт на сборных заглушках: ожидание сессий в живом процессе
// неотличимо от его отсутствия, потому что горутины сессии успевают дописать
// кадр закрытия и без ожидания, а в бою между возвратом Run и завершением
// процесса такого запаса нет.
func TestStopperFollowsShutdownOrder(t *testing.T) {
	var (
		mu    sync.Mutex
		steps []string
	)
	step := func(name string) {
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, name)
	}

	// Два настоящих слушателя, которые закрывает Shutdown: ранний без маршрута
	// pub, поздний с ним.
	serveOn := func() (*http.Server, string, chan struct{}) {
		srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoErrorf(t, err, "тесту нужен настоящий слушатель")
		drained := make(chan struct{})
		go func() {
			_ = srv.Serve(listener)
			close(drained)
		}()
		return srv, listener.Addr().String(), drained
	}
	early, earlyAddr, earlyDrained := serveOn()
	late, lateAddr, lateDrained := serveOn()
	accepts := func(address string) bool {
		c, err := net.Dial("tcp", address)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}

	stopper{
		cfg: config.Server{
			ShutdownDelay:   config.Duration(20 * time.Millisecond),
			ShutdownTimeout: config.Duration(2 * time.Second),
		},
		early: []*http.Server{early},
		late:  []*http.Server{late},
		restart: func(context.Context) int {
			step("предупреждение")
			return 1
		},
		release: func() {
			step("отмена запросов")
			if accepts(lateAddr) {
				step("pub ещё принимает")
			}
			if !accepts(earlyAddr) {
				step("sub уже закрыт")
			}
		},
		sessions: func(context.Context) error {
			step("ожидание сессий")
			return nil
		},
		publications: func(context.Context) error {
			step("ожидание публикаций")
			return nil
		},
		background: func() { step("фоновые циклы") },
		retire: func(context.Context) error {
			step("снятие записи процесса")
			return nil
		},
		shelf: &shelf{log: discardLogger(), items: []shelved{{name: "store", close: func() error {
			step("закрытие драйверов")
			return nil
		}}}},
		log: discardLogger(),
	}.run()

	<-earlyDrained
	<-lateDrained
	assert.Falsef(t, accepts(lateAddr), "к концу остановки закрыт и слушатель публикации")
	mu.Lock()
	defer mu.Unlock()
	assert.Equalf(t, []string{
		"предупреждение", "отмена запросов", "pub ещё принимает", "sub уже закрыт",
		"ожидание сессий", "ожидание публикаций", "фоновые циклы", "снятие записи процесса", "закрытие драйверов",
	}, steps,
		"остановка обязана предупредить, дать паузу, отменить запросы (слушатель публикации до этого принимает), "+
			"дождаться сессий, конвейеров публикаций, чьи ожидающие ушли раньше исполнения (ADR-0039), "+
			"фоновых циклов — и лишь затем снять запись процесса и закрыть драйверы")
}

// hangingStore — хранилище, у которого всё, что ходит в сервис, висит до
// release и срока не слушает: фиксация, проверка доступности, сборка мусора и
// закрытие. Так выглядят MySQL и PostgreSQL за полуоткрытым TCP у драйвера,
// не уважающего срок: sql.DB.Close ждёт начатые запросы, а они не кончаются.
type hangingStore struct {
	store
	release chan struct{}
	entered chan struct{}
}

func (s *hangingStore) hang() {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
}

func (s *hangingStore) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	s.hang()
	return s.store.Commit(ctx, tenant, drafts)
}

func (s *hangingStore) Ping(ctx context.Context) error {
	s.hang()
	return s.store.Ping(ctx)
}

func (s *hangingStore) CollectGarbage(ctx context.Context) (int, error) {
	s.hang()
	return s.store.CollectGarbage(ctx)
}

func (s *hangingStore) Close() error {
	s.hang()
	return s.store.Close()
}

// Остановка ограничена своими сроками, даже когда хранилище зависло (FR-47,
// ADR-0042): Run возвращается за shutdown_delay + shutdown_timeout с запасом в
// секунду на три closeFloor. Публикация висит в Commit, потому что в общем
// сроке ждутся конвейеры публикаций (ADR-0039); проверка доступности висит в
// Ping, закрытие в Close, и без срока Run не возвращался бы, а процесс висел
// бы до SIGKILL.
// «Остановка завершена» — последняя запись журнала: по ней видно, что процесс
// дошёл до конца, а не повис на закрытии.
func TestRunStopsWithinTimeoutsDespiteHangingStore(t *testing.T) {
	hs := &hangingStore{release: make(chan struct{}), entered: make(chan struct{}, 1)}
	original := storeFactories[config.DriverMemory]
	storeFactories[config.DriverMemory] = func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
		s, err := original(ctx, cfg, deps)
		hs.store = s
		return hs, err
	}
	t.Cleanup(func() { storeFactories[config.DriverMemory] = original })
	t.Cleanup(func() { close(hs.release) })

	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].Routes = []string{config.RouteSub, config.RoutePub}
	cfg.Server.ShutdownDelay = config.Duration(100 * time.Millisecond)
	cfg.Server.ShutdownTimeout = config.Duration(time.Second)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+address+"/bitrix/pub/?CHANNEL_ID=aa000000000000000000000000000001", strings.NewReader(`{"n":1}`))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")
	req.Header.Set("Message-Expiry", "3600")
	resp, err := testClient(t).Do(req)
	require.NoErrorf(t, err, "публикация обязана дойти до слушателя")
	require.NoError(t, resp.Body.Close())
	select {
	case <-hs.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("запись публикации не дошла до хранилища за три секунды")
	}

	cancel()
	budget := cfg.Server.ShutdownDelay.Duration() + cfg.Server.ShutdownTimeout.Duration() + time.Second
	select {
	case err := <-done:
		require.NoErrorf(t, err, "остановка с зависшим хранилищем уложилась в сроки: Run обязан вернуться без ошибки (FR-47)")
	case <-time.After(budget):
		t.Fatalf(
			"Run не вернулся за %s (shutdown_delay + shutdown_timeout + 1 с): остановка ждёт зависшее хранилище без срока, лог: %s",
			budget,
			out.String(),
		)
	}
	log := out.String()
	assert.Equalf(t, "остановка завершена", lastRecord(t, log)["msg"],
		"«остановка завершена» обязана быть последней записью журнала, лог: %s", log)

	// Зависшее хранилище держит и фоновый цикл (проверка доступности висит
	// в Ping), и своё закрытие. Каждый из последних шагов остановки получает
	// свой срок (closeFloor, ADR-0042): исправные порты закрываются, а запись
	// процесса снимается, хотя зависший цикл съел остаток общего. С общим для
	// трёх шагов сроком всё, что шло после зависшего цикла, получало бы
	// истёкший контекст и попадало бы в журнал как отказ.
	unclosed := logRecords(t, log, "драйвер не закрылся в отведённый таймаут")
	ports := make([]any, 0, len(unclosed))
	for _, rec := range unclosed {
		ports = append(ports, rec["port"])
	}
	assert.Equalf(t, []any{"store"}, ports,
		"в срок не закрывается только зависшее хранилище, исправные порты закрыты, лог: %s", log)
	assert.Emptyf(t, logRecords(t, log, "запись процесса не снята из реестра процессов"),
		"запись процесса обязана сниматься и после зависшего фонового цикла, лог: %s", log)
}

// lastRecord — последняя запись JSON-журнала.
func lastRecord(t *testing.T, log string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(log), "\n")
	require.NotEmptyf(t, lines, "журнал пуст")
	var rec map[string]any
	require.NoErrorf(
		t,
		json.Unmarshal([]byte(lines[len(lines)-1]), &rec),
		"последняя строка журнала обязана быть JSON: %q",
		lines[len(lines)-1],
	)
	return rec
}

// brokenCloseStore — хранилище, чьё закрытие отказывает.
type brokenCloseStore struct{ store }

func (s *brokenCloseStore) Close() error {
	_ = s.store.Close()
	return errors.New("файл базы не закрылся")
}

// «Остановка завершена» — последняя запись журнала, иначе по журналу нельзя
// было бы понять, дошёл ли процесс до конца. Драйверы закрываются до этой
// записи, и отказ закрытия не идёт следом за ней.
func TestShutdownCompletedIsTheLastRecord(t *testing.T) {
	original := storeFactories[config.DriverMemory]
	storeFactories[config.DriverMemory] = func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
		s, err := original(ctx, cfg, deps)
		return &brokenCloseStore{store: s}, err
	}
	t.Cleanup(func() { storeFactories[config.DriverMemory] = original })

	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	assert.Containsf(t, out.String(), "драйвер не закрылся", "отказ закрытия обязан попасть в журнал: %s", out.String())
	assert.Equalf(t, "остановка завершена", lastRecord(t, out.String())["msg"],
		"«остановка завершена» обязана быть последней записью журнала, лог: %s", out.String())
}
