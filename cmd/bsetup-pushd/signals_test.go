package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Сигналы проверяются в отдельном процессе: действие по умолчанию у SIGHUP и
// у второго SIGTERM — завершение процесса, и в процессе теста оно завершило бы
// сам прогон. Процесс — тот же тестовый бинарь, вызванный повторно с
// TestHelperServe.

// helperConfigVar — переменная, по которой тестовый бинарь становится serve.
// Имя без префикса BSPUSH_: переменную с ним serve счёл бы опечаткой в ключе
// конфигурации.
const helperConfigVar = "PUSHD_TEST_HELPER_SERVE_CONFIG"

// TestHelperServe — не тест, а процесс serve для тестов сигналов: без
// переменной helperConfigVar он ничего не делает.
func TestHelperServe(_ *testing.T) {
	path := os.Getenv(helperConfigVar)
	if path == "" {
		return
	}
	os.Exit(run([]string{"serve", "-config", path}, os.Stdout, os.Stderr))
}

// serveProcess — serve в отдельном процессе.
type serveProcess struct {
	cmd    *exec.Cmd
	out    *syncBuffer
	exited chan struct{}
	err    error
}

// signalConfig — serve с долгой остановкой: подписчик держит паузу
// shutdown_delay (30s), и без второго сигнала остановка заняла бы её целиком.
const signalConfig = `
[server]
mode = "standalone"
shutdown_delay = "30s"
shutdown_timeout = "30s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`

// startServe запускает serve над файлом конфигурации path; env — переменные
// процесса сверх окружения теста («имя=значение»).
func startServe(t *testing.T, path string, env ...string) *serveProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$")
	cmd.Env = append(append(os.Environ(), env...), helperConfigVar+"="+path)
	p := &serveProcess{cmd: cmd, out: &syncBuffer{}, exited: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = p.out, p.out
	// Игнорируемый сигнал переживает exec: serve, запущенный тестом в этом же
	// процессе, оставляет SIGHUP игнорируемым (signal.Ignore в cmdServe;
	// причина — у app.catchHangups), и процесс-потомок стартовал бы с ним:
	// проверка «SIGHUP не убил процесс»
	// ничего бы не доказывала. Перехваченный родителем сигнал fork
	// возвращает потомку к действию по умолчанию (signal.Reset игнорирования
	// не снимает).
	hold := make(chan os.Signal, 1)
	signal.Notify(hold, syscall.SIGHUP)
	err := cmd.Start()
	signal.Stop(hold)
	require.NoErrorf(t, err, "процесс serve обязан запускаться")
	go func() {
		p.err = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.exited
	})

	p.eventually(t, func() bool { return strings.Contains(p.out.String(), "процесс запущен") },
		10*time.Second, "serve обязан сообщить о запуске")
	return p
}

// eventually ждёт условия не дольше limit и, не дождавшись, падает с выводом
// процесса на момент отказа: аргументы Eventuallyf вычисляются до ожидания, и
// вывод в его сообщении был бы тем, что был до него.
func (p *serveProcess) eventually(t *testing.T, cond func() bool, limit time.Duration, what string) {
	t.Helper()
	if !assert.Eventually(t, cond, limit, 10*time.Millisecond) {
		t.Fatalf("%s, вывод: %s", what, p.out.String())
	}
}

// done сообщает, завершился ли процесс.
func (p *serveProcess) done() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// record — строковое значение атрибута key в первой записи журнала с
// сообщением msg.
func (p *serveProcess) record(t *testing.T, msg, key string) string {
	t.Helper()
	value, _ := p.field(t, msg, key).(string)
	return value
}

// field — значение атрибута key в первой записи журнала с сообщением msg.
func (p *serveProcess) field(t *testing.T, msg, key string) any {
	t.Helper()
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			return rec[key]
		}
	}
	t.Fatalf("в журнале нет записи %q, вывод: %s", msg, p.out.String())
	return nil
}

func (p *serveProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	require.NoErrorf(t, p.cmd.Process.Signal(sig), "отправка сигнала %s", sig)
}

// beginShutdownWithSubscriber паркует long-polling-подписчика, ради которого
// остановка держит паузу shutdown_delay, шлёт SIGTERM и ждёт, пока подписчик
// получит SERVER_RESTART: остановка начата и стоит в паузе.
func (p *serveProcess) beginShutdownWithSubscriber(t *testing.T) {
	t.Helper()
	address := p.record(t, "слушатель поднят", "address")
	metrics := p.record(t, "служебный слушатель поднят", "address")

	answered := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + address + "/bitrix/sub/?CHANNEL_ID=" +
			"aa000000000000000000000000000001.d9b23bd4fd20191425f35ac14f06d9d10e820be6")
		if err != nil {
			answered <- ""
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		answered <- string(body)
	}()
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsBody(metrics), `bsetup_push_connections{transport="longpoll"} 1`)
	}, 5*time.Second, 10*time.Millisecond, "опрос обязан припарковаться")

	p.signal(t, syscall.SIGTERM)
	select {
	case body := <-answered:
		require.Containsf(t, body, "SERVER_RESTART", "SIGTERM начинает остановку: подписчик предупреждён")
	case <-time.After(5 * time.Second):
		t.Fatalf("SIGTERM не начал остановку, вывод: %s", p.out.String())
	}
}

// waitExit ждёт завершения процесса не дольше limit.
func (p *serveProcess) waitExit(t *testing.T, limit time.Duration, what string) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(limit):
		t.Fatalf("%s: процесс не завершился за %s, вывод: %s", what, limit, p.out.String())
	}
}

// Второй SIGTERM во время остановки завершает процесс сразу: оператор, которому
// не хочется ждать shutdown_delay + shutdown_timeout, не обязан звать SIGKILL.
// Перехват сигнала не держится до конца Run: иначе второй SIGTERM поглощался
// бы (ADR-0042).
func TestSecondSigtermEndsShutdown(t *testing.T) {
	p := startServe(t, writeConfig(t, signalConfig))
	p.beginShutdownWithSubscriber(t)

	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 3*time.Second, "второй SIGTERM в паузе остановки")

	var exitErr *exec.ExitError
	require.ErrorAsf(t, p.err, &exitErr, "процесс обязан завершиться сигналом, а не штатно: %v", p.err)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.Truef(t, ok, "статус завершения обязан разбираться")
	assert.Truef(t, status.Signaled() && status.Signal() == syscall.SIGTERM,
		"процесс завершён действием SIGTERM по умолчанию, статус: %v", status)
}

// Настоящий SIGHUP во время мягкой остановки конфигурацию не перечитывает и
// процесс не убивает: перехват держится до конца остановки (ADR-0070 п. 9, см.
// app.catchHangups), сигнал оставляет запись, а остановка доходит до кода 0.
func TestSighupDuringShutdownKeepsShutdownGoing(t *testing.T) {
	p := startServe(t, writeConfig(t, strings.Replace(signalConfig, `shutdown_delay = "30s"`,
		`shutdown_delay = "2s"`, 1)))
	p.beginShutdownWithSubscriber(t)

	p.signal(t, syscall.SIGHUP)

	p.eventually(t, func() bool {
		return p.done() || strings.Contains(p.out.String(), "SIGHUP во время остановки: конфигурация не перечитывается")
	}, 5*time.Second, "SIGHUP во время остановки обязан оставить запись")
	if p.done() {
		t.Fatalf("SIGHUP во время остановки завершил процесс: %v, вывод: %s", p.err, p.out.String())
	}
	p.waitExit(t, 10*time.Second, "остановка после SIGHUP")
	require.NoErrorf(t, p.err, "остановка, переждавшая SIGHUP, — код 0, вывод: %s", p.out.String())
	assert.NotContainsf(t, p.out.String(), "конфигурация перечитана", "во время остановки конфигурация не перечитывается")
}

// reloadServeMain — serve с арендаторами в tenants.d: SIGHUP перечитывает их.
const reloadServeMain = `
[server]
mode = "standalone"
shutdown_timeout = "30s"
[tenants]
include = ["tenants.d/*.toml"]
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`

// kill -HUP заставляет работающий процесс перечитать файлы конфигурации и
// применить арендаторов (FR-57): новый файл tenants.d действует, процесс
// продолжает работать, а штатный SIGTERM после этого завершает его кодом 0.
// Действие SIGHUP по умолчанию — смерть без мягкой остановки
// (app.catchHangups).
func TestSighupReloadsTenantsInServe(t *testing.T) {
	// Способ защиты публикации — у обоих: второй портал без него — отказ
	// перечитывания (FR-62).
	root := writeTree(t, "config.toml", reloadServeMain,
		"tenants.d/default.toml", oneTenant+"publish_auth = \"network\"\n")
	p := startServe(t, filepath.Join(root, "config.toml"), "RUNTIME_DIRECTORY="+t.TempDir())
	require.NoErrorf(t, os.WriteFile(filepath.Join(root, "tenants.d", "portal-b.toml"),
		[]byte("[[tenant]]\nid = \"portal-b\"\nkey = \"k\"\npublish_auth = \"network\"\n"), 0o600),
		"новый файл арендаторов записывается")

	p.signal(t, syscall.SIGHUP)

	// Смерть процесса проверяется первой: без перехвата SIGHUP убивает его до
	// записи в журнал, и тогда отказ называет причину смерти, а не «нет
	// записи».
	p.eventually(t, func() bool {
		return p.done() || strings.Contains(p.out.String(), "конфигурация перечитана")
	},
		5*time.Second, "SIGHUP обязан перечитать конфигурацию")
	if p.done() {
		t.Fatalf("SIGHUP завершил процесс: %v, вывод: %s", p.err, p.out.String())
	}
	assert.Equalf(t, []any{"portal-b"}, p.field(t, "конфигурация перечитана", "added"),
		"арендатор нового файла применён, вывод: %s", p.out.String())
	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 10*time.Second, "SIGTERM после SIGHUP")
	assert.NoErrorf(t, p.err, "штатная остановка после SIGHUP — код 0, вывод: %s", p.out.String())
}

// SIGHUP перечитывает пару TLS отдельно от арендаторов (FR-63, ADR-0077):
// битая пара даёт свою запись об отказе, а арендатор нового файла применяется.
// Загрузчик, проверяющий пару вместе с набором, отверг бы весь набор.
func TestSighupInServeKeepsBrokenPairAndAppliesTenants(t *testing.T) {
	cert, key := tlsFiles(t)
	main := strings.Replace(reloadServeMain, "routes = [\"sub\"]\n",
		"routes = [\"sub\"]\n[listener.tls]\ncert_file = \""+cert+"\"\nkey_file = \""+key+"\"\n", 1)
	root := writeTree(t, "config.toml", main, "tenants.d/default.toml", oneTenant+"publish_auth = \"network\"\n")
	p := startServe(t, filepath.Join(root, "config.toml"), "RUNTIME_DIRECTORY="+t.TempDir())
	require.NoError(t, os.WriteFile(cert, []byte("не PEM"), 0o600))
	require.NoErrorf(t, os.WriteFile(filepath.Join(root, "tenants.d", "portal-b.toml"),
		[]byte("[[tenant]]\nid = \"portal-b\"\nkey = \"k\"\npublish_auth = \"network\"\n"), 0o600),
		"новый файл арендаторов записывается")

	p.signal(t, syscall.SIGHUP)

	p.eventually(t, func() bool {
		return strings.Contains(p.out.String(), "конфигурация перечитана") ||
			strings.Contains(p.out.String(), "перечитывание конфигурации отвергнуто")
	}, 5*time.Second, "SIGHUP обязан закончиться записью об итоге")
	assert.Equalf(t, []any{"portal-b"}, p.field(t, "конфигурация перечитана", "added"),
		"битая пара не отвергает арендаторов, вывод: %s", p.out.String())
	assert.Equalf(t, cert, p.record(t, "пара TLS не перечитана: действует прежняя", "cert_file"),
		"отказ пары — своя запись, вывод: %s", p.out.String())
}
