package app

import (
	"context"
	"log/slog"
	"time"

	"bsetup-push/internal/stats"
)

const gcInterval = 5 * time.Minute

const storeOpGC = "gc"

func collectGarbage(
	ctx context.Context,
	st store,
	interval time.Duration,
	metrics *stats.Metrics,
	logger *slog.Logger,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := st.CollectGarbage(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				metrics.DriverFailed(stats.DriverStore, storeOpGC)
				logger.Error("сборка мусора в хранилище не удалась", slog.Any("error", err))
			case removed > 0:
				logger.Info("сборка мусора в хранилище", slog.Int("removed", removed))
			}
		}
	}
}
