package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/version"
)

// syncBuffer — потокобезопасный буфер: Run пишет лог из своих горутин, тест
// читает из своей.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runConfig собирает минимальный работоспособный конфиг: один
// слушатель на свободном порту, драйверы без внешних зависимостей, json-лог.
// Служебный слушатель тоже на свободном порту: умолчание 127.0.0.1:9090 занял
// бы один и тот же адрес во всех случаях пакета разом.
func runConfig(t *testing.T, address string) config.Config {
	t.Helper()
	src := `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[[listener]]
address = "` + address + `"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовый конфиг обязан быть валидным")
	return cfg
}

func startRun(cfg config.Config, warnings []string, out *syncBuffer) (chan error, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, warnings, out, fixedReload(cfg)) }()
	return done, cancel
}

// fixedReload — перечитывание, которое отдаёт ту же конфигурацию: тестам,
// которые SIGHUP не шлют, свежей конфигурации взять неоткуда, а Run требует
// загрузчик.
func fixedReload(cfg config.Config) Reload {
	return Reload{Load: func(func(string) (string, bool), []string) (config.Config, []string, error) {
		return cfg, nil, nil
	}}
}

func waitStarted(t *testing.T, out *syncBuffer) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return strings.Contains(out.String(), "процесс запущен") },
		3*time.Second, 10*time.Millisecond, "Run обязан сообщить о запуске записью «процесс запущен»")
}

func waitDone(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run не завершился за 5 секунд после команды остановки")
		return nil
	}
}

// Скелет graceful shutdown (FR-47): остановка пишет в лог начало и конец и
// завершает Run без ошибки — по ней cmd отдаёт код выхода 0.
func TestRunStopsCleanlyAndLogsShutdownBounds(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	cancel()

	require.NoErrorf(t, waitDone(t, done), "плановая остановка обязана завершаться без ошибки, лог: %q", out.String())
	assert.Containsf(t, out.String(), "остановка начата", "лог обязан фиксировать начало остановки, лог: %q", out.String())
	assert.Containsf(
		t,
		out.String(),
		"остановка завершена",
		"лог обязан фиксировать конец остановки, лог: %q",
		out.String(),
	)
}

// Лог в format = "json" даёт валидный JSON на каждую строку —
// на всём цикле процесса, от запуска до остановки.
func TestRunEmitsValidJSONPerLineOverFullLifecycle(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), []string{"учебное предупреждение"}, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.NotEmptyf(t, lines, "цикл процесса обязан оставить записи в логе")
	for i, line := range lines {
		assert.Truef(t, json.Valid([]byte(line)), "строка %d лога не является валидным JSON: %q", i, line)
	}
}

// Предупреждения валидатора не блокируют запуск, но обязаны быть видны при
// старте serve.
func TestRunLogsConfigWarnings(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), []string{"первое предупреждение", "второе предупреждение"}, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	assert.Containsf(t, out.String(), "первое предупреждение", "лог обязан нести каждое предупреждение валидатора")
	assert.Containsf(t, out.String(), "второе предупреждение", "лог обязан нести каждое предупреждение валидатора")
}

// uid процесса генерируется на старте и виден в логе: тот же uid несут шина
// и реестр процессов.
func TestRunLogsProcessUID(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	started := logRecord(t, out.String(), "процесс запущен")
	uid, _ := started["uid"].(string)
	assert.Regexpf(
		t,
		`.+-\d+-[0-9a-f]{8}$`,
		uid,
		"запись о запуске обязана нести uid вида hostname-pid-суффикс, получено %q",
		uid,
	)
}

// Запись «процесс запущен» несёт версию сборки (NFR-30): по журналу видно,
// какая версия поднялась, — на эту запись опираются проверка после замены
// оригинала (docs/deployment.md §7, шаг 5) и стенд приёмки после обновления.
// Реестр процессов её тоже несёт, но у пакета — и с фрагментом bitrix-env —
// он в памяти и снаружи не виден.
func TestRunLogsBuildVersionAtStart(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	cancel()
	require.NoError(t, waitDone(t, done))

	started := logRecord(t, out.String(), "процесс запущен")
	assert.Equalf(t, version.String(), started["version"],
		"запись о запуске обязана нести версию сборки, получено %v", started)
}

// Слушатель поднимается по-настоящему: адрес из лога принимает HTTP-запрос.
// Слушатель поднят с одним маршрутом sub, поэтому корневой путь не совпадает ни
// с одним префиксом и получает 404 (docs/compatibility.md §1.2).
func TestRunServesHTTPOnConfiguredListener(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	rec := logRecord(t, out.String(), "слушатель поднят")
	address, _ := rec["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес, запись: %v", rec)

	assert.Equalf(t, http.StatusNotFound, probe(t, http.MethodGet, "http://"+address+"/"),
		"корневой путь не входит ни в один маршрут слушателя")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Занятый адрес — отказ при старте целиком, а не процесс с частью слушателей
// («явный отказ вместо неработающей конфигурации»).
func TestRunFailsFastWhenAddressBusy(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "тесту нужен занятый порт")
	defer func() { _ = occupied.Close() }() // закрытие слушателя теста: отказывать ему некуда

	runErr := runWithin(t, runConfig(t, occupied.Addr().String()))

	require.Errorf(t, runErr, "занятый адрес обязан валить старт")
	assert.Containsf(t, runErr.Error(), occupied.Addr().String(), "ошибка обязана называть занятый адрес: %v", runErr)
}

// Драйвер, допустимый конфигом, но не имеющий фабрики, — отказ при старте, а
// не процесс без порта: молчаливо запуститься с таким конфигом означало бы
// принимать публикации и терять их без единого сообщения.
//
// Таких имён в конфигурации нет вовсе — множества совпадают (NFR-09), —
// поэтому охраняющая ветка вызывается напрямую: она обязана пережить и
// следующее пополнение списка драйверов.
func TestBuildFailsOnDriverWithoutImplementation(t *testing.T) {
	empty := map[string]factory[store]{}

	_, err := build(t.Context(), "store", empty, config.Driver{Name: config.DriverMySQL}, driverDeps{})

	require.Errorf(t, err, "драйвер без фабрики обязан валить старт")
	assert.Containsf(t, err.Error(), config.DriverMySQL, "ошибка обязана называть драйвер: %v", err)
	assert.Containsf(t, err.Error(), "store", "ошибка обязана называть порт: %v", err)
	assert.Containsf(t, err.Error(), "не реализован", "ошибка обязана называть причину: %v", err)
}

// Драйвер, который не открылся, — тоже отказ при старте: процесс без хранилища
// принимал бы публикации и терял их молча.
//
// Отсутствующего каталога для этого мало: драйвер sqlite создаёт каталог базы
// сознательно, чтобы первый запуск в пресете standalone не упирался в
// «нет такого каталога». Непроходимым путь делает обычный файл на месте
// каталога — MkdirAll на нём отказывает и подделкой не является: ровно так
// выглядит опечатка в dsn у эксплуатанта.
func TestRunFailsWhenStoreCannotBeOpened(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "не-каталог")
	require.NoErrorf(t, os.WriteFile(blocker, []byte("файл на месте каталога"), 0o600),
		"тесту нужен обычный файл на месте каталога базы")

	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Store = config.Driver{Name: config.DriverSQLite, DSN: filepath.Join(blocker, "store.db")}

	err := runWithin(t, cfg)

	require.Errorf(t, err, "неоткрывшееся хранилище обязано валить старт")
	assert.Containsf(t, err.Error(), "store", "ошибка обязана называть порт: %v", err)
}

// runWithin запускает Run и требует, чтобы он завершился сам. Отказ при старте
// обязан быть отказом, а не запуском: без этой рамки Run, дошедший до ожидания
// сигнала, повесил бы весь пакет вместо того, чтобы упасть внятно.
func runWithin(t *testing.T, cfg config.Config) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, nil, &syncBuffer{}, fixedReload(cfg)) }()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run не отказал при старте, а ушёл в обслуживание: отказ драйвера остался незамеченным")
		return nil
	}
}

// Таймауты слушателя приходят из [server]; WriteTimeout не задаётся никогда —
// он ограничил бы весь цикл записи ответа и убил long-polling, держащий
// соединение до 40 секунд (architecture.md §8). Тест — страховка от «починки».
func TestListenerServerCarriesTimeoutsButNeverWriteTimeout(t *testing.T) {
	srv := newServer(context.Background(), config.Server{
		ReadHeaderTimeout: config.Duration(7 * time.Second),
		IdleTimeout:       config.Duration(9 * time.Second),
		MaxHeaderBytes:    4096,
	}, log.New(io.Discard, "", 0), http.NotFoundHandler())

	assert.Equalf(t, 7*time.Second, srv.ReadHeaderTimeout, "read_header_timeout обязан приходить из конфига")
	assert.Equalf(t, 9*time.Second, srv.IdleTimeout, "idle_timeout обязан приходить из конфига")
	assert.Equalf(t, 4096, srv.MaxHeaderBytes, "max_header_bytes обязан приходить из конфига")
	assert.Zerof(t, srv.WriteTimeout, "WriteTimeout обязан оставаться нулевым: он убьёт long-polling (architecture.md §8)")
}

// logRecord находит в json-логе первую запись с данным msg и разбирает её.
func logRecord(t *testing.T, logText, msg string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "строка лога обязана быть JSON: %q", line)
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("в логе нет записи %q, лог: %q", msg, logText)
	return nil
}
