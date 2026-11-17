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

// Фоновые циклы процесса. Вынесено из run.go по сущности: сборка графа
// зависимостей и то, что процесс делает по расписанию, — разные заботы
// (NFR-03). Сами циклы живут рядом со своими предметами: сборка мусора в gc.go,
// публикация записи процесса в stats.go, перечитывание арендаторов в reload.go.

// backgroundDeps — всё, что нужно фоновым циклам. Структурой, а не семью
// позиционными параметрами: перепутать соседние ничего не стоило бы.
type backgroundDeps struct {
	cfg      config.Config
	core     *push.Core
	store    store
	process  *stats.Process
	metrics  *stats.Metrics
	observer *observability
	logger   *slog.Logger

	// Перечитывание по SIGHUP: реестр арендаторов с источниками, держатели
	// пар TLS слушателей, как перечитывать конфигурацию, кому о нём сообщать,
	// сами сигналы и признак начатой остановки.
	tenants  tenantSet
	certs    *listenerCerts
	reload   Reload
	notify   *notifier
	hangups  <-chan os.Signal
	stopping <-chan struct{}
}

// startBackground запускает фоновые циклы: приём с шины, сборку мусора, проверку
// доступности драйверов и публикацию записи процесса. Все живут переданным
// контекстом, чтобы останавливаться и при плановом сигнале, и при отказе
// слушателя.
//
// Перечитывание арендаторов — по SIGHUP и, когда арендаторы приходят из БД,
// по расписанию — запускает вторая возвращённая функция, после того как
// слушатели подняты: SIGHUP, пришедший во время старта, ждёт в буфере
// перехвата, и процесс, ещё не обслуживающий, конфигурацию не перечитывает
// (ADR-0070). Ждут его те же workers.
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

// probeDrivers держит метрику доступности драйверов свежей. Первая проверка
// идёт сразу: до неё gauge стоят нулями, и снимок метрик, сделанный раньше
// первого тика, читался бы как «все порты недоступны».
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
