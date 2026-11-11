package app

import (
	"context"
	"log/slog"
	"time"

	"bsetup-push/internal/stats"
)

// gcInterval — период обхода сборщика мусора хранилища. Ключа конфигурации у
// него нет сознательно: схема конфигурации согласована, горизонты задаются в
// [limits], а частота обхода на наблюдаемое поведение не влияет, пока она много
// меньше горизонта. Заводить настройку без нужды дороже, чем взять константу.
const gcInterval = 5 * time.Minute

// storeOpGC — имя обхода в счётчике отказов драйверов. Операцией порта Store
// сборка мусора не является (её зовёт процесс, а не ядро, ADR-0008), поэтому и
// имя её живёт здесь, а не рядом с остальными в internal/push.
const storeOpGC = "gc"

// collectGarbage периодически чистит протухшее: драйверы умеют CollectGarbage,
// но сами себя не вызывают — периодический обход принадлежит процессу, а не
// ядру (ADR-0008). Отказ драйвера цикл не прекращает: хранилище может быть
// недоступно временно, а история от этого не становится вечной.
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
				// Остановка процесса: обрыв обхода здесь плановый, и жаловаться
				// на него в лог нечего.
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
