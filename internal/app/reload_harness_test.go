package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Короткая shutdown_delay позволяет остановке уложиться в срок waitDone.
const reloadMain = `
[server]
mode = "standalone"
shutdown_timeout = "5s"
shutdown_delay = "200ms"
[tenants]
include = ["tenants.d/*.toml"]
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["pub"]
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`

func portalFile(id string) string {
	return "[[tenant]]\nid = \"" + id + "\"\nkey = \"k\"\nclient_id = \"client-" + id + "\"\npublish_auth = \"network\"\n"
}

const (
	reloadApplied   = "конфигурация перечитана"
	reloadRefused   = "перечитывание конфигурации отвергнуто: действуют прежние арендаторы; пары TLS перечитываются отдельно"
	restartRequired = "изменения вне арендаторов не применены: нужен перезапуск"
)

type reloadable struct {
	t       *testing.T
	root    string
	runtime string
	vars    []string
	hangups chan os.Signal
	out     *syncBuffer
	// loads учитывает и начальную загрузку.
	loads atomic.Int32

	onLoad      func(n int32)
	beforeWrite func(record []byte)

	done     chan error
	cancel   context.CancelFunc
	stopOnce sync.Once
	stopErr  error
}

func newReloadable(t *testing.T, vars []string, files ...string) *reloadable {
	t.Helper()
	p := &reloadable{t: t, root: t.TempDir(), runtime: t.TempDir(), vars: vars,
		hangups: make(chan os.Signal, 1), out: &syncBuffer{}}
	p.write(files...)
	return p
}

func startReloadable(t *testing.T, vars []string, files ...string) *reloadable {
	t.Helper()
	p := newReloadable(t, vars, files...)
	p.start()
	return p
}

func (p *reloadable) load(getenv func(string) (string, bool), environ []string) (config.Config, []string, error) {
	return p.loadWith(config.ReloadEnv, getenv, environ)
}

func (p *reloadable) loadWith(
	loader func(string, func(string) (string, bool), []string) (config.Config, []string, error),
	getenv func(string) (string, bool),
	environ []string,
) (config.Config, []string, error) {
	if n := p.loads.Add(1); p.onLoad != nil {
		p.onLoad(n)
	}
	return loader(filepath.Join(p.root, "config.toml"), getenv, environ)
}

func (p *reloadable) start() {
	p.t.Helper()
	env := snapshotEnv(p.vars)
	cfg, warnings, err := p.loadWith(config.LoadEnv, env.lookup, env.list())
	require.NoErrorf(p.t, err, "тестовая конфигурация обязана загружаться: %v", err)
	ctx, cancel := context.WithCancel(context.Background())
	p.done, p.cancel = make(chan error, 1), cancel
	reload := Reload{Load: p.load, Environ: p.vars, RuntimeDir: p.runtime, Hangups: p.hangups}
	go func() { p.done <- Run(ctx, cfg, warnings, hookedWriter{p}, reload) }()
	p.t.Cleanup(func() { _ = p.stop() })
	waitStarted(p.t, p.out)
}

func (p *reloadable) stop() error {
	p.stopOnce.Do(func() {
		p.cancel()
		p.stopErr = waitDone(p.t, p.done)
	})
	return p.stopErr
}

func (p *reloadable) write(files ...string) {
	p.t.Helper()
	for i := 0; i+1 < len(files); i += 2 {
		path := filepath.Join(p.root, filepath.FromSlash(files[i]))
		require.NoErrorf(p.t, os.MkdirAll(filepath.Dir(path), 0o750), "каталог файла %s", files[i])
		require.NoErrorf(p.t, os.WriteFile(path, []byte(files[i+1]), 0o600), "файл %s", files[i])
	}
}

func (p *reloadable) remove(name string) {
	p.t.Helper()
	require.NoErrorf(p.t, os.Remove(filepath.Join(p.root, filepath.FromSlash(name))), "удаление %s", name)
}

func (p *reloadable) hangup() map[string]any {
	p.t.Helper()
	return p.awaitOutcome(func() { p.hangups <- syscall.SIGHUP })
}

func (p *reloadable) handOff(vars ...string) map[string]any {
	p.t.Helper()
	return p.awaitOutcome(func() {
		require.NoErrorf(p.t, HandOff(p.runtime, vars, func() error {
			p.hangups <- syscall.SIGHUP
			return nil
		}), "передача окружения обязана записываться")
	})
}

func (p *reloadable) awaitOutcome(send func()) map[string]any {
	p.t.Helper()
	before := len(p.records(reloadApplied, reloadRefused))
	send()
	if !assert.Eventually(p.t, func() bool { return len(p.records(reloadApplied, reloadRefused)) > before },
		3*time.Second, 5*time.Millisecond) {
		p.t.Fatalf("SIGHUP обязан закончиться записью об итоге перечитывания, журнал: %s", p.out.String())
	}
	return p.records(reloadApplied, reloadRefused)[before]
}

func (p *reloadable) records(msgs ...string) []map[string]any {
	var found []map[string]any
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		for _, msg := range msgs {
			if rec["msg"] == msg {
				found = append(found, rec)
			}
		}
	}
	return found
}

func (p *reloadable) publish(clientID string) int {
	p.t.Helper()
	return publishAs(p.t, routeAddress(p.t, p.out, config.RoutePub), clientID)
}

func (p *reloadable) metric() string {
	p.t.Helper()
	return scrapeMetrics(p.t, observabilityAddress(p.t, p.out))
}

func (p *reloadable) handoffPath() string { return filepath.Join(p.runtime, handoffFile) }

type hookedWriter struct{ p *reloadable }

func (w hookedWriter) Write(record []byte) (int, error) {
	if w.p.beforeWrite != nil {
		w.p.beforeWrite(record)
	}
	return w.p.out.Write(record)
}
