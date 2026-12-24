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

const defaultStatsInterval = 120 * time.Second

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

		ClusterMode: cfg.Bus.Name != config.DriverLocal,
		Counters:    counters,
		Channels:    h.Channels,
		Presence:    pr,
		Metrics:     metrics,
	})
}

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

func announce(ctx context.Context, p *stats.Process, refresh func(context.Context)) error {
	if err := p.Publish(ctx); err != nil {
		return err
	}
	if refresh != nil {
		refresh(ctx)
	}
	return nil
}
