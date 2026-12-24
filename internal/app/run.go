package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
	"bsetup-push/internal/version"
)

// Run возвращает отказ старта или слушателя; плановая остановка даёт nil.
func Run(
	ctx context.Context,
	cfg config.Config,
	warnings []string,
	stdout io.Writer,
	reload Reload,
) error {
	if reload.Load == nil {
		return errNoConfigLoader
	}
	logger, closeLog, err := newLogger(cfg.Log, stdout)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeLog(); cerr != nil {
			logger.Error("закрытие файла лога", slog.Any("error", cerr))
		}
	}()

	slog.SetDefault(logger)

	hangups, releaseHangups := catchHangups(reload, logger)
	defer releaseHangups()

	for _, w := range warnings {
		logger.Warn("предупреждение конфигурации", slog.String("warning", w))
	}

	uid, err := newProcessUID(cfg.Server.InstanceSuffix)
	if err != nil {
		return fmt.Errorf("uid процесса: %w", err)
	}

	// Метрики нужны до создания драйвера шины: он считает разрывы с первого подключения.
	metrics := stats.NewMetrics()

	shelf := &shelf{log: logger}
	defer shelf.closeWithin(cfg.Server.ShutdownTimeout.Duration())

	notify := newNotifier(getenvOf(reload.Environ), logger)
	deps := driverDeps{Limits: cfg.Limits, Origin: uid, Metrics: metrics, Logger: logger}
	st, bs, pr, tenants, err := openBackends(ctx, cfg, deps, shelf, notify)
	if err != nil {
		return err
	}

	connections := hub.New(hub.Options{
		BufferBytes: int64(cfg.Server.MaxBufferBytes),
		Metrics:     metrics,
		Logger:      logger,
	})
	counters := stats.NewCounters()
	process := newProcessStats(cfg, uid, connections, counters, pr, metrics)

	// Один origin для драйвера и ядра исключает двойную доставку (FR-38).
	core := push.New(push.Options{
		Store:    st,
		Bus:      bs,
		Presence: pr,
		Hub:      connections,
		Origin:   deps.Origin,
		Limits:   cfg.Limits,
		Metrics:  metrics,
		Logger:   logger,

		StoreTimeout: cfg.Store.OpTimeout.Duration(),
		BusTimeout:   cfg.Bus.OpTimeout.Duration(),
	})

	tr, err := transport.New(transport.Options{
		Core:            core,
		Tenants:         tenants.registry,
		Paths:           cfg.Paths,
		TrustedProxies:  cfg.Security.TrustedProxies,
		Counters:        counters,
		Metrics:         metrics,
		Logger:          logger,
		ReadBodyTimeout: cfg.Server.ReadBodyTimeout.Duration(),

		MaxConnections:        cfg.Limits.MaxConnections,
		MaxConnectionsPerAddr: cfg.Limits.MaxConnectionsPerAddr,
		OnlineTTL:             cfg.Limits.OnlineTTL.Duration(),
	})
	if err != nil {
		return err
	}

	handlers := make([]http.Handler, len(cfg.Listeners))
	for i, lc := range cfg.Listeners {
		if handlers[i], err = tr.Handler(lc.Routes); err != nil {
			return fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
	}

	observer, err := newObservability(cfg.Observability, metrics,
		ports{store: st, bus: bs, presence: pr}, logger)
	if err != nil {
		return err
	}

	certs, err := loadListenerCerts(cfg.Listeners, metrics, logger)
	if err != nil {
		return err
	}
	listeners, err := listen(ctx, cfg.Listeners, certs)
	if err != nil {
		return err
	}

	serviceListener, err := listenObservability(ctx, cfg.Observability.Address)
	if err != nil {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		return err
	}

	// Первая запись до обслуживания нужна соседям до первого тика (ADR-0044).
	if err := announce(ctx, process, core.RefreshPeers); err != nil {
		logger.Error("первая запись процесса не опубликована", slog.Any("error", err))
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Фоновые циклы переживают сигнал, чтобы доставлять конверты в паузе (ADR-0042).
	background, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBackground()

	workers, startReloading := startBackground(background, backgroundDeps{
		cfg:      cfg,
		core:     core,
		store:    st,
		process:  process,
		metrics:  metrics,
		observer: observer,
		logger:   logger,
		tenants:  tenants,
		certs:    certs,
		reload:   reload,
		notify:   notify,
		hangups:  hangups,
		stopping: ctx.Done(),
	})

	// Shutdown не отменяет запросы; long-poll может пережить срок остановки.
	// ErrShutdown позволяет транспорту отличить её от ухода клиента (ADR-0007).
	requests, cancelRequests := context.WithCancelCause(context.Background())
	stopRequests := func() { cancelRequests(transport.ErrShutdown) }
	defer stopRequests()

	up := startServers(requests, cfg, logger, newServerErrors(logger, metrics), observer,
		serviceListener, listeners, handlers)

	logger.Info("процесс запущен",
		slog.String("version", version.String()),
		slog.String("mode", cfg.Server.Mode),
		slog.String("uid", uid),
		slog.String("store", cfg.Store.Name),
		slog.String("bus", cfg.Bus.Name),
		slog.String("presence", cfg.Presence.Name))
	notify.ready("")
	startReloading()

	var cause error
	select {
	case <-ctx.Done():
	case cause = <-up.errs:
		logger.Error("отказ слушателя", slog.Any("error", cause))
	}
	stop()
	notify.stopping()

	stopper{
		cfg:          cfg.Server,
		early:        up.early,
		late:         up.late,
		restart:      core.BroadcastShutdown,
		release:      stopRequests,
		sessions:     tr.WaitSessions,
		publications: core.Drain,
		background:   func() { stopBackground(); workers.Wait() },
		retire:       process.Remove,
		shelf:        shelf,
		log:          logger,
	}.run()
	return cause
}
