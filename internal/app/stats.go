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

// defaultStatsInterval — период публикации записи процесса, когда online_ttl не
// задан. Нулевое значение в конфигурации означает «не задано», как и у
// драйверов: период в ноль секунд означал бы публикацию в цикле без пауз.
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

// publishStats публикует запись процесса раз в период. Своего ключа
// конфигурации у периода нет: срок жизни записи в реестре —
// online_ttl + online_delta (FR-33), и публиковаться она обязана чаще этого
// срока. Берётся online_ttl — та же пара «период и запас», что у оригинала
// (60 и 70 секунд, cluster.js:82-89).
//
// Отказ реестра цикл не прекращает: присутствие может быть недоступно
// временно, а перестать публиковаться означало бы исчезнуть из реестра
// процессов всего кластера до перезапуска (ADR-0044).
//
// После каждой удачной публикации цикл перечитывает реестр процессов (refresh —
// push.Core.RefreshPeers): ядро помнит, есть ли в кластере другие инстансы
// (ADR-0044).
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

// announce публикует запись процесса и, если публикация удалась, перечитывает
// реестр процессов: своя запись в нём в этот момент заведомо есть, и ядро
// вправе считать реестр без неё стёртым (ADR-0044).
func announce(ctx context.Context, p *stats.Process, refresh func(context.Context)) error {
	if err := p.Publish(ctx); err != nil {
		return err
	}
	if refresh != nil {
		refresh(ctx)
	}
	return nil
}
