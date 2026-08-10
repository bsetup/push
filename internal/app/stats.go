package app

import (
	"context"
	"log/slog"
	"os"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/version"
)

// defaultStatsInterval — период публикации записи процесса, когда online_ttl не
// задан. Нулевое значение в конфигурации означает «не задано», как и у
// драйверов: период в ноль секунд означал бы публикацию в цикле без пауз.
const defaultStatsInterval = 120 * time.Second

// newProcessStats собирает статистику процесса. Реестр соединений приходит
// готовым, а не берётся у ядра: ядру нужны счётчики, статистике — реестр, и
// собранный заранее hub разрывает эту зависимость по кругу.
func newProcessStats(cfg config.Config, uid string, h *hub.Hub, counters *stats.Counters, pr presence, metrics *stats.Metrics) *stats.Process {
	return stats.NewProcess(stats.ProcessOptions{
		UID:     uid,
		PID:     os.Getpid(),
		Version: version.String(),
		// Кластер — это шина, а не режим из конфигурации: с local-шиной
		// процесс никого, кроме себя, не обслуживает, каким бы ни был пресет
		// (docs/compatibility.md §9.2).
		ClusterMode: cfg.Bus.Name != config.DriverLocal,
		Limits:      statsLimits(cfg.Limits),
		Counters:    counters,
		Channels:    h.Channels,
		Presence:    pr,
		Metrics:     metrics,
	})
}

// statsLimits — лимиты в том составе, в каком их видит клиент (§9.2). Это не
// config.Limits: там горизонты хранилища и присутствия, которых в выдаче нет.
//
// maxRequestsPerSecond — предел публикующего класса и только при включённом
// ограничителе: выключенный отдаётся нулём, потому что порог, который ни к чему
// не приводит, в выдаче эффективных значений был бы обманом (ADR-0018).
func statsLimits(l config.Limits) push.StatsLimits {
	rps := 0
	if l.RateLimitEnabled {
		rps = l.RateLimitPubRPS
	}
	return push.StatsLimits{
		MaxPayload:            l.MaxPayload,
		MaxConnPerChannel:     l.MaxConnPerChannel,
		MaxMessagesPerRequest: l.MaxMessagesPerRequest,
		MaxChannelsPerRequest: l.MaxChannelsPerRequest,
		MaxRequestsPerSecond:  rps,
	}
}

// publishStats публикует запись процесса раз в период. Своего ключа
// конфигурации у периода нет: срок жизни записи в реестре —
// online_ttl + online_delta (FR-33), и публиковаться она обязана чаще этого
// срока. Берётся online_ttl — та же пара «период и запас», что у оригинала
// (60 и 70 секунд, cluster.js:82-89).
//
// Отказ реестра цикл не прекращает: присутствие может быть недоступно
// временно, а перестать публиковаться означало бы исчезнуть из /server-stat/
// всего кластера до перезапуска.
func publishStats(ctx context.Context, p *stats.Process, interval time.Duration, logger *slog.Logger) {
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
			if err := p.Publish(ctx); err != nil && ctx.Err() == nil {
				logger.Error("запись процесса не опубликована", slog.Any("error", err))
			}
		}
	}
}
