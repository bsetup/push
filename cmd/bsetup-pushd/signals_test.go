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

// Сигналы проверяются в отдельном процессе: иначе они завершили бы тестовый процесс.

// helperConfigVar без BSPUSH_: иначе serve сочтёт её опечаткой конфигурации.
const helperConfigVar = "PUSHD_TEST_HELPER_SERVE_CONFIG"

func TestHelperServe(_ *testing.T) {
	path := os.Getenv(helperConfigVar)
	if path == "" {
		return
	}
	os.Exit(run([]string{"serve", "-config", path}, os.Stdout, os.Stderr))
}

type serveProcess struct {
	cmd    *exec.Cmd
	out    *syncBuffer
	exited chan struct{}
	err    error
}

// Пауза оставляет время прервать остановку вторым сигналом.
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

func launchServe(t *testing.T, path string, env ...string) *serveProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$")
	cmd.Env = append(append(os.Environ(), env...), helperConfigVar+"="+path)
	p := &serveProcess{cmd: cmd, out: &syncBuffer{}, exited: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = p.out, p.out
	// Игнорируемый SIGHUP переживает exec и дал бы ложный проход теста.
	// signal.Notify перехватывает сигнал в родителе, а exec возвращает
	// перехваченный сигнал потомка к действию по умолчанию.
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
	return p
}

func startServe(t *testing.T, path string, env ...string) *serveProcess {
	t.Helper()
	p := launchServe(t, path, env...)
	p.eventually(t, func() bool {
		return p.done() || strings.Contains(p.out.String(), "процесс запущен")
	}, 10*time.Second, "serve обязан сообщить о запуске")
	if p.done() {
		t.Fatalf("serve завершился до запуска: %v, вывод: %s", p.err, p.out.String())
	}
	return p
}

// Аргументы Eventuallyf вычисляются до ожидания, поэтому журнал читается после него.
func (p *serveProcess) eventually(t *testing.T, cond func() bool, limit time.Duration, what string) {
	t.Helper()
	if !assert.Eventually(t, cond, limit, 10*time.Millisecond) {
		t.Fatalf("%s, вывод: %s", what, p.out.String())
	}
}

func (p *serveProcess) done() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (p *serveProcess) record(t *testing.T, msg, key string) string {
	t.Helper()
	value, _ := p.field(t, msg, key).(string)
	return value
}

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

func (p *serveProcess) waitExit(t *testing.T, limit time.Duration, what string) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(limit):
		t.Fatalf("%s: процесс не завершился за %s, вывод: %s", what, limit, p.out.String())
	}
}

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

func TestSighupReloadsTenantsInServe(t *testing.T) {
	root := writeTree(t, "config.toml", reloadServeMain,
		"tenants.d/default.toml", oneTenant+"publish_auth = \"network\"\n")
	p := startServe(t, filepath.Join(root, "config.toml"), "RUNTIME_DIRECTORY="+t.TempDir())
	require.NoErrorf(t, os.WriteFile(filepath.Join(root, "tenants.d", "portal-b.toml"),
		[]byte("[[tenant]]\nid = \"portal-b\"\nkey = \"k\"\npublish_auth = \"network\"\n"), 0o600),
		"новый файл арендаторов записывается")

	p.signal(t, syscall.SIGHUP)

	// Смерть процесса проверяется первой, чтобы назвать сигнал причиной отказа.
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
