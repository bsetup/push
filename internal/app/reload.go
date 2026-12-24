package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

type Reload struct {
	Load func(getenv func(string) (string, bool), environ []string) (config.Config, []string, error)

	Environ []string

	// Пустой RuntimeDir отключает передачу окружения от reload.
	RuntimeDir string

	// nil Hangups означает, что Run устанавливает перехват сам.
	Hangups <-chan os.Signal
}

var errNoConfigLoader = errors.New("перечитывание конфигурации: не передан загрузчик (Reload.Load)")

// Ранний перехват не даёт SIGHUP завершить процесс при старте (ADR-0070).
// Буфер сохраняет сигнал до готовности; повторные сигналы сливаются.
// После Run сигнал игнорируется до выхода процесса.
// Ожидающий сигнал может сопровождать свежий файл передачи: его не удаляют.
func catchHangups(r Reload, log *slog.Logger) (<-chan os.Signal, func()) {
	hangups, release := r.Hangups, func() {}
	if hangups == nil {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		hangups, release = hup, func() { signal.Ignore(syscall.SIGHUP) }
	}
	if len(hangups) == 0 {
		removeStaleHandoff(r.RuntimeDir, log)
	}
	return hangups, release
}

// Полями reloader владеет одна горутина run.
type reloader struct {
	running config.Config
	load    func(getenv func(string) (string, bool), environ []string) (config.Config, []string, error)
	env     environment
	dir     string

	registry *tenant.Registry
	// listed равен nil при tenants.source = "sql".
	listed  *tenant.ConfigSource
	applied []config.Tenant

	certs *listenerCerts

	// Нулевой interval означает отсутствие таблицы арендаторов.
	interval time.Duration

	notify  *notifier
	metrics *stats.Metrics
	log     *slog.Logger
}

func newReloader(
	cfg config.Config,
	set tenantSet,
	certs *listenerCerts,
	r Reload,
	notify *notifier,
	metrics *stats.Metrics,
	log *slog.Logger,
) *reloader {
	rl := &reloader{
		running:  cfg,
		load:     r.Load,
		env:      snapshotEnv(r.Environ),
		dir:      r.RuntimeDir,
		registry: set.registry,
		listed:   set.listed,
		certs:    certs,
		notify:   notify,
		metrics:  metrics,
		log:      log,
	}
	if set.listed != nil {
		rl.applied = cfg.TenantList
	}
	if cfg.Tenants.Source != config.TenantSourceConfig {
		rl.interval = cfg.Tenants.ReloadInterval.Duration()
	}
	return rl
}

func (r *reloader) run(ctx context.Context, stopping <-chan struct{}, hangups <-chan os.Signal) {
	var tick <-chan time.Time
	if r.interval > 0 {
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hangups:
			select {
			case <-stopping:
				r.log.Warn("SIGHUP во время остановки: конфигурация не перечитывается")
			default:
				r.reloadOnHangup(ctx)
			}
		case <-tick:
			r.guarded(ctx, r.poll, func() { r.metrics.DriverFailed(stats.DriverTenants, tenantsOpReload) })
		}
	}
}

// READY отправляется даже после паники, иначе юнит останется reloading.
func (r *reloader) reloadOnHangup(ctx context.Context) {
	r.notify.reloading()
	var out hangupOutcome
	r.guarded(ctx, func(ctx context.Context) { r.hangup(ctx, &out) },
		func() { r.metrics.ConfigReloaded(stats.ReloadRefused) })
	r.notify.ready(out.status())
}

func (r *reloader) guarded(ctx context.Context, reload func(context.Context), count func()) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if r.listed != nil {
			r.listed.Replace(r.applied)
		}
		count()
		r.log.Error("перечитывание арендаторов упало с паникой",
			slog.String("panic", fmt.Sprint(p)), slog.String("stack", string(debug.Stack())))
	}()
	reload(ctx)
}

func (r *reloader) poll(ctx context.Context) {
	if err := r.reloadRegistry(ctx); err != nil && ctx.Err() == nil {
		r.metrics.DriverFailed(stats.DriverTenants, tenantsOpReload)
		r.log.Error("перезагрузка арендаторов не удалась", slog.Any("error", err))
	}
}

func (r *reloader) reloadRegistry(ctx context.Context) error {
	if r.interval > 0 {
		return reloadWithin(ctx, r.registry, r.interval)
	}
	return r.registry.Reload(ctx)
}

// Общий срок не даёт зависшему чтению БД остановить цикл перечитывания.
func reloadWithin(ctx context.Context, registry *tenant.Registry, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return registry.Reload(ctx)
}
