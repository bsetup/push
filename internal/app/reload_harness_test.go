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

// Перечитывание конфигурации по SIGHUP (FR-57, ADR-0070) проверяется снаружи,
// через Run. Конфигурация читается из файлов временного каталога тем же
// загрузчиком, что у serve; SIGHUP приходит по своему каналу;
// RUNTIME_DIRECTORY — временный каталог. Решение об арендаторе видно по коду
// ответа публикации (publishAs).

// reloadMain — основной файл перечитываемого процесса: арендаторы лежат в
// tenants.d, публикация и подписка — на своих слушателях. Пауза остановки
// короткая: с умолчанием server.shutdown_delay остановка подписчика не
// уложилась бы в срок waitDone.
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

// portalFile — файл арендаторов с арендатором id: ключ «k» (им подписан
// parkedChannel), clientId — client-<id>, публикацию защищает сеть. Порталов в
// наборах несколько, и способ объявлен у каждого (FR-62).
func portalFile(id string) string {
	return "[[tenant]]\nid = \"" + id + "\"\nkey = \"k\"\nclient_id = \"client-" + id + "\"\npublish_auth = \"network\"\n"
}

// Записи журнала об итоге перечитывания.
const (
	reloadApplied   = "конфигурация перечитана"
	reloadRefused   = "перечитывание конфигурации отвергнуто: действуют прежние арендаторы; пары TLS перечитываются отдельно"
	restartRequired = "изменения вне арендаторов не применены: нужен перезапуск"
)

// reloadable — Run над файлами каталога root с перечитыванием по каналу
// hangups и передачей окружения через каталог runtime.
type reloadable struct {
	t       *testing.T
	root    string
	runtime string
	vars    []string
	hangups chan os.Signal
	out     *syncBuffer
	// loads — сколько раз загружалась конфигурация, первая загрузка тоже.
	loads atomic.Int32
	// onLoad, если задан до start, зовётся в начале каждой загрузки с её
	// номером, первая — 1; beforeWrite — перед каждой записью журнала Run.
	onLoad      func(n int32)
	beforeWrite func(record []byte)

	done     chan error
	cancel   context.CancelFunc
	stopOnce sync.Once
	stopErr  error
}

// newReloadable раскладывает файлы — пары «путь от каталога — содержимое» —
// и готовит процесс с окружением vars («имя=значение»), не запуская его.
func newReloadable(t *testing.T, vars []string, files ...string) *reloadable {
	t.Helper()
	p := &reloadable{t: t, root: t.TempDir(), runtime: t.TempDir(), vars: vars,
		hangups: make(chan os.Signal, 1), out: &syncBuffer{}}
	p.write(files...)
	return p
}

// startReloadable — newReloadable и start.
func startReloadable(t *testing.T, vars []string, files ...string) *reloadable {
	t.Helper()
	p := newReloadable(t, vars, files...)
	p.start()
	return p
}

// load — загрузчик перечитывания serve: тот же файл, окружение — снимок,
// пару TLS перечитывает слушатель (config.ReloadEnv).
func (p *reloadable) load(getenv func(string) (string, bool), environ []string) (config.Config, []string, error) {
	return p.loadWith(config.ReloadEnv, getenv, environ)
}

// loadWith загружает файл загрузчиком loader, считая загрузки.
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

// start загружает конфигурацию со снимком vars и проверкой пар TLS, как serve
// при старте, запускает Run и ждёт записи «процесс запущен».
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

// stop останавливает процесс и ждёт его; повторный вызов отдаёт тот же итог.
func (p *reloadable) stop() error {
	p.stopOnce.Do(func() {
		p.cancel()
		p.stopErr = waitDone(p.t, p.done)
	})
	return p.stopErr
}

// write кладёт файлы в каталог конфигурации, заменяя одноимённые.
func (p *reloadable) write(files ...string) {
	p.t.Helper()
	for i := 0; i+1 < len(files); i += 2 {
		path := filepath.Join(p.root, filepath.FromSlash(files[i]))
		require.NoErrorf(p.t, os.MkdirAll(filepath.Dir(path), 0o750), "каталог файла %s", files[i])
		require.NoErrorf(p.t, os.WriteFile(path, []byte(files[i+1]), 0o600), "файл %s", files[i])
	}
}

// remove удаляет файл каталога конфигурации.
func (p *reloadable) remove(name string) {
	p.t.Helper()
	require.NoErrorf(p.t, os.Remove(filepath.Join(p.root, filepath.FromSlash(name))), "удаление %s", name)
}

// hangup шлёт SIGHUP и возвращает запись об итоге перечитывания.
func (p *reloadable) hangup() map[string]any {
	p.t.Helper()
	return p.awaitOutcome(func() { p.hangups <- syscall.SIGHUP })
}

// handOff делает то же, что подкоманда reload: оставляет снимок окружения
// vars («имя=значение») в RUNTIME_DIRECTORY и шлёт SIGHUP. Возвращает запись
// об итоге перечитывания.
func (p *reloadable) handOff(vars ...string) map[string]any {
	p.t.Helper()
	return p.awaitOutcome(func() {
		require.NoErrorf(p.t, HandOff(p.runtime, vars, func() error {
			p.hangups <- syscall.SIGHUP
			return nil
		}), "передача окружения обязана записываться")
	})
}

// awaitOutcome исполняет send и ждёт новой записи об итоге перечитывания:
// перечитывания идут одно за другим, и запись после send — его.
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

// records — записи журнала с одним из сообщений msgs, по порядку.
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

// publish публикует от имени арендатора clientID и отдаёт код ответа: 200 —
// арендатор известен, 400 — 4036.
func (p *reloadable) publish(clientID string) int {
	p.t.Helper()
	return publishAs(p.t, routeAddress(p.t, p.out, config.RoutePub), clientID)
}

// metric — выдача /metrics процесса.
func (p *reloadable) metric() string {
	p.t.Helper()
	return scrapeMetrics(p.t, observabilityAddress(p.t, p.out))
}

// handoffPath — файл передачи окружения процесса.
func (p *reloadable) handoffPath() string { return filepath.Join(p.runtime, handoffFile) }

// hookedWriter — журнал Run в p.out через p.beforeWrite.
type hookedWriter struct{ p *reloadable }

func (w hookedWriter) Write(record []byte) (int, error) {
	if w.p.beforeWrite != nil {
		w.p.beforeWrite(record)
	}
	return w.p.out.Write(record)
}
