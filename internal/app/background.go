package app

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
)

type backgroundDeps struct {
	cfg      config.Config
	core     *push.Core
	store    store
	process  *stats.Process
	metrics  *stats.Metrics
	observer *observability
	logger   *slog.Logger

	tenants  tenantSet
	certs    *listenerCerts
	reload   Reload
	notify   *notifier
	hangups  <-chan os.Signal
	stopping <-chan struct{}
}

// startBackground запускает циклы до отмены ctx; WaitGroup ожидает их окончания.
// Возвращённая функция запускает перечитывание после поднятия слушателей.
// SIGHUP, пришедший при старте, ждёт в буфере catchHangups (ADR-0070).
// Та же WaitGroup ожидает и перечитывание.
func startBackground(ctx context.Context, d backgroundDeps) (*sync.WaitGroup, func()) {
	var workers sync.WaitGroup

	run := func(loop func()) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			loop()
		}()
	}

	run(func() {
		if err := d.core.Consume(ctx); err != nil {
			d.logger.Error("приём с шины прекращён", slog.Any("error", err))
		}
	})
	run(func() { collectGarbage(ctx, d.store, gcInterval, d.metrics, d.logger) })
	run(func() { probeDrivers(ctx, d.observer) })
	run(func() {
		publishStats(ctx, d.process, d.cfg.Limits.OnlineTTL.Duration(), d.logger, d.core.RefreshPeers)
	})
	reloader := newReloader(d.cfg, d.tenants, d.certs, d.reload, d.notify, d.metrics, d.logger)
	return &workers, func() { run(func() { reloader.run(ctx, d.stopping, d.hangups) }) }
}

// Первая проверка сразу исключает ложные нули gauge до первого тика.
func probeDrivers(ctx context.Context, o *observability) {
	if o == nil {
		return
	}
	o.probe(ctx)

	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.probe(ctx)
		}
	}
}
