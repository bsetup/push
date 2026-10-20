package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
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
// TestHelperServe (шаг 23, критерий готовности).

// helperConfigVar — переменная, по которой тестовый бинарь становится serve.
// Не BSPUSH_: такую serve счёл бы опечаткой в ключе конфигурации.
const helperConfigVar = "PUSHD_TEST_HELPER_SERVE_CONFIG"

// TestHelperServe — не тест, а процесс serve для тестов сигналов: без
// переменной helperConfigVar он ничего не делает.
func TestHelperServe(t *testing.T) {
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
// shutdown_delay, и без второго сигнала процесс жил бы ещё полминуты.
const signalConfig = `
[server]
mode = "standalone"
shutdown_delay = "30s"
shutdown_timeout = "30s"
[security]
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

func startServe(t *testing.T) *serveProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$") //nolint:gosec // G204: свой же тестовый бинарь
	cmd.Env = append(os.Environ(), helperConfigVar+"="+writeConfig(t, signalConfig))
	p := &serveProcess{cmd: cmd, out: &syncBuffer{}, exited: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = p.out, p.out
	require.NoErrorf(t, cmd.Start(), "процесс serve обязан запускаться")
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

// record — значение атрибута key в первой записи журнала с данным msg.
func (p *serveProcess) record(t *testing.T, msg, key string) string {
	t.Helper()
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			value, _ := rec[key].(string)
			return value
		}
	}
	t.Fatalf("в журнале нет записи %q, вывод: %s", msg, p.out.String())
	return ""
}

func (p *serveProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	require.NoErrorf(t, p.cmd.Process.Signal(sig), "отправка сигнала %s", sig)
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
// До шага 23 перехват сигнала держался до конца Run, и второй SIGTERM
// поглощался (П4-04, П8-13).
func TestSecondSigtermEndsShutdown(t *testing.T) {
	p := startServe(t)
	address := p.record(t, "слушатель поднят", "address")
	metrics := p.record(t, "служебный слушатель поднят", "address")

	// Припаркованный опрос — подписчик, ради которого остановка держит паузу.
	answered := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + address + "/bitrix/sub/?CHANNEL_ID=" + //nolint:noctx // опрос живёт до остановки процесса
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
		resp, err := http.Get("http://" + metrics + "/metrics") //nolint:noctx // условие ожидания
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(body), `bsetup_push_connections{transport="longpoll"} 1`)
	}, 5*time.Second, 10*time.Millisecond, "опрос обязан припарковаться")

	p.signal(t, syscall.SIGTERM)
	select {
	case body := <-answered:
		require.Containsf(t, body, "SERVER_RESTART", "первый SIGTERM начинает остановку: подписчик предупреждён")
	case <-time.After(5 * time.Second):
		t.Fatalf("первый SIGTERM не начал остановку, вывод: %s", p.out.String())
	}

	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 3*time.Second, "второй SIGTERM в паузе остановки")

	var exitErr *exec.ExitError
	require.Truef(t, errors.As(p.err, &exitErr), "процесс обязан завершиться сигналом, а не штатно: %v", p.err)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.Truef(t, ok, "статус завершения обязан разбираться")
	assert.Truef(t, status.Signaled() && status.Signal() == syscall.SIGTERM,
		"процесс завершён действием SIGTERM по умолчанию, статус: %v", status)
}

// SIGHUP процесс не завершает: перечитывания конфигурации у него нет, а
// действие по умолчанию — смерть без мягкой остановки (П8-06). Сигнал
// оставляет запись в журнале, процесс продолжает обслуживать, а штатный
// SIGTERM после него завершает его кодом 0.
func TestSighupDoesNotStopServe(t *testing.T) {
	p := startServe(t)
	metrics := p.record(t, "служебный слушатель поднят", "address")

	p.signal(t, syscall.SIGHUP)
	// Ждём либо записи, либо смерти процесса — и смерть проверяем первой: без
	// перехвата SIGHUP убивает процесс раньше, чем тот успел бы что-то
	// записать, и отказ обязан называть причину, а не «нет записи».
	p.eventually(t, func() bool { return p.done() || strings.Contains(p.out.String(), "SIGHUP игнорируется") },
		5*time.Second, "SIGHUP обязан оставить запись в журнале")
	if p.done() {
		t.Fatalf("SIGHUP завершил процесс: %v, вывод: %s", p.err, p.out.String())
	}
	resp, err := http.Get("http://" + metrics + "/healthz") //nolint:noctx // проба живого процесса
	require.NoErrorf(t, err, "после SIGHUP процесс обязан отвечать")
	require.NoError(t, resp.Body.Close())
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "после SIGHUP процесс жив")

	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 10*time.Second, "SIGTERM после SIGHUP")
	assert.NoErrorf(t, p.err, "штатная остановка после SIGHUP — код 0, вывод: %s", p.out.String())
}
