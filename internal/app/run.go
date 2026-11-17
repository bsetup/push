// Package app — DI-корень bsetup-pushd: сборка графа зависимостей по
// конфигурации, лайфсайкл процесса от старта до graceful shutdown, логгер
// процесса и uid процесса. Таблицы фабрик драйверов трёх портов живут здесь же
// (ADR-0003). Логгер запроса с request_id принадлежит транспорту — его
// единственный производитель, middleware на входе в обработчик
// (docs/development.md §4).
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

// Run применяет конфигурацию и ведёт процесс от старта до остановки: логгер,
// uid процесса, слушатели из [[listener]], служебный слушатель наблюдаемости,
// ожидание SIGTERM/SIGINT или отмены ctx, затем мягкая остановка — рассылка
// SERVER_RESTART, пауза shutdown_delay, закрытие WebSocket кодом 1001 и
// ожидание начатых запросов (FR-47, ADR-0007; порядок шагов — в shutdown.go).
// SIGHUP перечитывает конфигурацию и применяет арендаторов (FR-57, reload.go).
// Под systemd о готовности, перечитывании и остановке процесс сообщает в
// NOTIFY_SOCKET из reload.Environ (NFR-31, notify.go).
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

	// Единственный вызов slog.SetDefault на запуск: всё, что не получило
	// логгер явно, пишет туда же, куда и корень процесса.
	slog.SetDefault(logger)

	// SIGHUP перехватывается раньше всего прочего, если его ещё не перехватил
	// serve: действие по умолчанию у него — завершение без мягкой остановки.
	hangups, releaseHangups := catchHangups(reload, logger)
	defer releaseHangups()

	for _, w := range warnings {
		logger.Warn("предупреждение конфигурации", slog.String("warning", w))
	}

	uid, err := newProcessUID(cfg.Server.InstanceSuffix)
	if err != nil {
		return fmt.Errorf("uid процесса: %w", err)
	}

	// Метрики собираются раньше драйверов: разрыв шины считается уже её
	// драйвером, то есть с первой же попытки подключения (NFR-16).
	metrics := stats.NewMetrics()

	// Драйверы и арендаторы собираются до слушателей: конфигурация с
	// недоступным портом или без арендаторов неработоспособна целиком, и
	// занимать под неё сетевые адреса незачем. Закрываются они в конце
	// остановки — в её сроке и до записи «остановка завершена» (shelf); при
	// отказе старта — сразу.
	shelf := &shelf{log: logger}
	defer shelf.closeWithin(cfg.Server.ShutdownTimeout.Duration())

	notify := newNotifier(getenvOf(reload.Environ), logger)
	deps := driverDeps{Limits: cfg.Limits, Origin: uid, Metrics: metrics, Logger: logger}
	st, bs, pr, tenants, err := openBackends(ctx, cfg, deps, shelf, notify)
	if err != nil {
		return err
	}

	// Реестр соединений собирается здесь, а не внутри ядра: он нужен обоим —
	// ядру как реестр, записи процесса как источник числа каналов.
	connections := hub.New(hub.Options{
		BufferBytes: int64(cfg.Server.MaxBufferBytes),
		Metrics:     metrics,
		Logger:      logger,
	})
	counters := stats.NewCounters()
	process := newProcessStats(cfg, uid, connections, counters, pr, metrics)

	// Origin берётся из тех же deps, что уехали в драйверы: uid у процесса
	// один, и FR-38 проверяется по нему дважды — в приёмнике драйвера и в
	// Core.Consume. Два независимых присваивания могли бы разъехаться, и
	// разъезд был бы виден только двойной доставкой в бою.
	core := push.New(push.Options{
		Store:    st,
		Bus:      bs,
		Presence: pr,
		Hub:      connections,
		Origin:   deps.Origin,
		Limits:   cfg.Limits,
		Metrics:  metrics,
		Logger:   logger,

		// Сроки операций конвейера публикаций — те же, что у драйверов:
		// конвейер один на арендатора, и ядро не полагается на то, что
		// драйвер ограничит операцию сам (ADR-0039).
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
	})
	if err != nil {
		return err
	}

	// Обработчики собираются до открытия портов: слушатель с непонятным
	// набором маршрутов неработоспособен, и занимать под него адрес незачем.
	handlers := make([]http.Handler, len(cfg.Listeners))
	for i, lc := range cfg.Listeners {
		if handlers[i], err = tr.Handler(lc.Routes); err != nil {
			return fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
	}

	// Служебный слушатель собирается вместе с остальными и до открытия портов:
	// неразбираемая сеть в observability.pprof_allow — отказ при старте, а не
	// профилировщик, открытый всем (ADR-0015).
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

	// Служебный адрес открывается после [[listener]]: он вспомогательный, и
	// занимать его под конфигурацию, которая всё равно не поднимется, незачем.
	serviceListener, err := listenObservability(ctx, cfg.Observability.Address)
	if err != nil {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		return err
	}

	// Первая запись о процессе уходит в реестр до того, как слушатели начнут
	// отвечать, а не с первым тиком цикла: иначе восстановление шины других
	// инстансов (ADR-0044) и inspect -processes первые две минуты видели бы
	// кластер без этого процесса (FR-40, cluster.js:88). Отказ публикации
	// старт не валит — присутствие может быть недоступно временно, а
	// обслуживать клиентов процесс обязан и в это время (NFR-13).
	if err := announce(ctx, process, core.RefreshPeers); err != nil {
		logger.Error("первая запись процесса не опубликована", slog.Any("error", err))
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Фоновые циклы процесса: приём с шины, сборка мусора, перечитывание
	// арендаторов. Живут своим контекстом, а не контекстом сигнала: в паузе
	// остановки подписчики ещё подключены, и конверты остальных инстансов
	// доходят до них так же, как публикации этого. Останавливает циклы сама
	// остановка — после ожидания сессий и публикаций; SIGHUP с её начала
	// (ctx.Done) конфигурацию не перечитывает.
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

	// Контекст запросов отменяется на остановке — после паузы shutdown_delay:
	// http.Server.Shutdown закрывает слушатели и ждёт возврата обработчиков, но
	// контексты запросов не трогает, а long-polling держит соединение до сорока
	// секунд — дольше server.shutdown_timeout. Через BaseContext отмена доходит
	// до каждого запроса: припаркованный опрос отвечает немедленно, а
	// WebSocket закрывается кодом 1001 (ADR-0007).
	// Отмена — с причиной transport.ErrShutdown: по ней транспорт отличает
	// остановку от клиента, бросившего запрос.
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
	// Готовность — когда слушатели обслуживают, и раньше перечитывания:
	// SIGHUP старта ждал в буфере перехвата и обрабатывается теперь, и его
	// RELOADING=1 приходит в systemd после первого READY=1 (ADR-0071).
	notify.ready("")
	startReloading()

	var cause error
	select {
	case <-ctx.Done():
	case cause = <-up.errs:
		logger.Error("отказ слушателя", slog.Any("error", cause))
	}
	// Перехват сигналов снимается сразу: второй SIGTERM или Ctrl-C во время
	// остановки завершает процесс действием по умолчанию — оператор, которому
	// не хочется ждать shutdown_delay + shutdown_timeout, не обязан звать
	// SIGKILL.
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
