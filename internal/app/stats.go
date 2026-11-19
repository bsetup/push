package app

import (
	"context"
	"log/slog"
	"os"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/version"
)

// defaultStatsInterval — период публикации записи процесса, когда
// limits.online_ttl не задан: ноль в конфигурации значит «не задано», а период
// в ноль секунд означал бы публикацию в цикле без пауз.
const defaultStatsInterval = 120 * time.Second

// newProcessStats собирает запись процесса для реестра процессов. Реестр
// соединений приходит готовым: тот же экземпляр получает ядро (run.go).
func newProcessStats(
	cfg config.Config,
	uid string,
	h *hub.Hub,
	counters *stats.Counters,
	pr presence,
	metrics *stats.Metrics,
) *stats.Process {
	return stats.NewProcess(stats.ProcessOptions{
		UID:     uid,
		PID:     os.Getpid(),
		Version: version.String(),
		// Кластер — это шина, а не режим из конфигурации: с local-шиной
		// процесс никого, кроме себя, не обслуживает, каким бы ни был пресет.
		ClusterMode: cfg.Bus.Name != config.DriverLocal,
		Counters:    counters,
		Channels:    h.Channels,
		Presence:    pr,
		Metrics:     metrics,
	})
}

// publishStats публикует запись процесса раз в период. Ключа конфигурации у
// периода нет: запись живёт в реестре online_ttl + online_delta (FR-33), и
// публиковаться она должна чаще. Период — online_ttl: у оригинала та же пара
// «период и запас» (60 и 70 секунд, cluster.js:82-89).
//
// Отказ реестра цикл не прекращает: присутствие может быть недоступно
// временно, а перестать публиковаться означало бы исчезнуть из реестра
// процессов всего кластера до перезапуска (ADR-0044). После удачной
// публикации цикл зовёт refresh (Core.RefreshPeers).
func publishStats(ctx context.Context, p *stats.Process, interval time.Duration, logger *slog.Logger,
	refresh func(context.Context)) {
	if interval <= 0 {
		interval = defaultStatsInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := announce(ctx, p, refresh); err != nil && ctx.Err() == nil {
				logger.Error("запись процесса не опубликована", slog.Any("error", err))
			}
		}
	}
}

// announce публикует запись процесса и после удачной публикации зовёт refresh:
// своя запись в реестре в этот момент заведомо есть (Core.RefreshPeers,
// ADR-0044).
func announce(ctx context.Context, p *stats.Process, refresh func(context.Context)) error {
	if err := p.Publish(ctx); err != nil {
		return err
	}
	if refresh != nil {
		refresh(ctx)
	}
	return nil
}
