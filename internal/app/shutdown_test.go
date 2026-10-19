package app

import (
	"context"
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

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
)

// Критерий шага 13: по сигналу остановки живой подписчик получает
// SERVER_RESTART, а следом — кадр закрытия с кодом 1001 (FR-47, ADR-0007,
// docs/compatibility.md §10). Оригинал не делает ни того, ни другого: он не
// обрабатывает SIGTERM вовсе, и перезапуск выглядит для браузера сетевым сбоем.
func TestRunWarnsSubscriberAndClosesWithGoingAway(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	// Пауза между предупреждением и закрытием — та же, что в бою, только
	// короче: проверяется её наличие, а не длительность.
	cfg.Server.ShutdownDelay = config.Duration(200 * time.Millisecond)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	conn, resp, err := websocket.Dial(t.Context(),
		"ws://"+address+"/bitrix/subws/?CHANNEL_ID="+parkedChannel, nil)
	require.NoErrorf(t, err, "апгрейд обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	defer func() { _ = conn.CloseNow() }()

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

// Пауза между предупреждением и закрытием обязана быть выдержана: она и есть
// то, ради чего рассылка существует — клиентскому JS нужно время запланировать
// переподключение с разбросом (ADR-0007).
func TestRunHoldsShutdownDelayBetweenWarningAndClose(t *testing.T) {
	const delay = 700 * time.Millisecond
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Server.ShutdownDelay = config.Duration(delay)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	conn, _, err := websocket.Dial(t.Context(), "ws://"+address+"/bitrix/subws/?CHANNEL_ID="+parkedChannel, nil)
	require.NoErrorf(t, err, "апгрейд обязан проходить")
	defer func() { _ = conn.CloseNow() }()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRead()

	started := time.Now()
	cancel()
	_, _, err = conn.Read(readCtx)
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
// принимается вовсе: слушатели закрываются первым делом (FR-47).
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
		resp, err := client.Get("http://" + address + "/bitrix/sub/?CHANNEL_ID=" + parkedChannel) //nolint:noctx // запрос обязан пережить контекст теста
		if err != nil {
			poll <- answer{}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		poll <- answer{code: resp.StatusCode, body: string(body)}
	}()

	// Опрос обязан быть у сервера к началу остановки: иначе тест проверял бы
	// обрыв неустановленного соединения.
	require.Neverf(t, func() bool { return len(poll) > 0 }, 300*time.Millisecond, 20*time.Millisecond,
		"long-poll обязан парковаться, а не отвечать немедленно")

	cancel()

	// Пока идёт пауза shutdown_delay, слушатель уже закрыт: новое соединение
	// не устанавливается вовсе.
	require.Eventuallyf(t, func() bool {
		resp, err := client.Get("http://" + address + "/bitrix/sub/") //nolint:noctx // тесту нужен именно отказ соединения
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
// каком шаге процесс задержался (docs/deployment.md §8.2).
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

// Пауза выдерживается ради клиентов, которым уже ушло предупреждение. Если
// предупреждать было некого, ждать нечего: слушатели к этому моменту закрыты,
// и новых подписчиков появиться неоткуда. Иначе перезапуск простаивающего узла
// стоил бы shutdown_delay на ровном месте.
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

// Порядок шагов остановки — договорённость с клиентом (ADR-0007), а не деталь
// реализации, поэтому он проверяется прямо: слушатели закрываются, подписчикам
// уходит предупреждение, выдерживается пауза, отменяется контекст запросов, и
// только потом процесс ждёт живые WebSocket-сессии.
//
// Проверка на сборных заглушках, а не на живом процессе, намеренно: ожидание
// сессий с живым процессом неотличимо от его отсутствия — горутины сессии в том
// же процессе успевают дописать кадр закрытия и без ожидания, а в бою между
// возвратом Run и завершением процесса такого запаса нет.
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

	drained := make(chan struct{})
	srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "тесту нужен настоящий слушатель: Shutdown закрывает именно его")
	go func() {
		_ = srv.Serve(listener)
		close(drained)
	}()

	stopper{
		cfg:     config.Server{ShutdownDelay: config.Duration(20 * time.Millisecond), ShutdownTimeout: config.Duration(2 * time.Second)},
		servers: []*http.Server{srv},
		restart: func(context.Context) int {
			step("предупреждение")
			return 1
		},
		release: func() { step("отмена запросов") },
		sessions: func(context.Context) error {
			step("ожидание сессий")
			return nil
		},
		publications: func(context.Context) error {
			step("ожидание публикаций")
			return nil
		},
		log: discardLogger(),
	}.run()

	<-drained
	mu.Lock()
	defer mu.Unlock()
	assert.Equalf(t, []string{"предупреждение", "отмена запросов", "ожидание сессий", "ожидание публикаций"}, steps,
		"остановка обязана предупредить, дать паузу, отменить запросы, дождаться сессий и лишь затем — "+
			"конвейеров публикаций, чьи ожидающие ушли раньше исполнения (ADR-0039)")
}

// hangingStore — хранилище, у которого запись висит до release: так выглядят
// MySQL и PostgreSQL за полуоткрытым TCP, когда у операции нет срока.
type hangingStore struct {
	store
	release chan struct{}
	entered chan struct{}
}

func (s *hangingStore) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return s.store.Append(ctx, tenant, msg, rcpt)
}

// Остановка ограничена своими сроками, даже когда хранилище зависло: Run
// возвращается за shutdown_delay + shutdown_timeout с запасом в секунду. На
// коде до шага 20 ожидание отложенных записей срока не имело — в логе уже
// «остановка завершена», а процесс висел до SIGKILL (П4-04); с шага 20
// конвейеры публикаций ждутся в общем сроке остановки (ADR-0039).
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
	case <-done:
	case <-time.After(budget):
		t.Fatalf("Run не вернулся за %s (shutdown_delay + shutdown_timeout + 1 с): остановка ждёт зависшую запись без срока", budget)
	}
}
