// Package app — DI-корень bsetup-pushd: сборка графа зависимостей по
// конфигурации, лайфсайкл процесса от старта до graceful shutdown, логгер
// процесса и uid процесса. Таблицы фабрик драйверов трёх портов живут здесь же
// (ADR-0003). Логгер запроса с request_id принадлежит транспорту — его
// единственный производитель, middleware на входе в обработчик
// (docs/development.md §4).
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
	"bsetup-push/internal/version"
)

// Run применяет конфигурацию и ведёт процесс от старта до остановки: логгер,
// uid процесса, слушатели из [[listener]], ожидание SIGTERM/SIGINT или отмены
// ctx, затем скелет graceful shutdown — http.Server.Shutdown в пределах
// server.shutdown_timeout с записями в лог о начале и конце остановки (FR-47).
// Рассылка SERVER_RESTART, пауза shutdown_delay и закрытие WebSocket кодом
// 1001 добавляются в шаге 13 — им нужны hub и Bus (ADR-0007).
func Run(ctx context.Context, cfg config.Config, warnings []string, stdout io.Writer) error {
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

	for _, w := range warnings {
		logger.Warn("предупреждение конфигурации", slog.String("warning", w))
	}

	uid, err := newProcessUID(cfg.Server.InstanceSuffix)
	if err != nil {
		return fmt.Errorf("uid процесса: %w", err)
	}

	// Драйверы собираются до слушателей: конфигурация с недоступным портом
	// неработоспособна целиком, и занимать под неё сетевые адреса незачем.
	deps := driverDeps{Limits: cfg.Limits, Origin: uid, Logger: logger}
	st, err := build(ctx, "store", storeFactories, cfg.Store, deps)
	if err != nil {
		return err
	}
	defer closeDriver(logger, "store", st)

	bs, err := build(ctx, "bus", busFactories, cfg.Bus, deps)
	if err != nil {
		return err
	}
	defer closeDriver(logger, "bus", bs)

	pr, err := build(ctx, "presence", presenceFactories, cfg.Presence, deps)
	if err != nil {
		return err
	}
	defer closeDriver(logger, "presence", pr)

	// Реестр соединений собирается здесь, а не внутри ядра: он нужен обоим —
	// ядру как реестр, статистике как источник числа каналов
	// (docs/compatibility.md §9.2), — и собранный заранее разрывает зависимость
	// по кругу «ядру нужны счётчики, статистике нужен реестр».
	connections := hub.New(hub.Options{Logger: logger})
	counters := stats.NewCounters(stats.CountersOptions{})
	process := newProcessStats(cfg, uid, connections, counters, pr)

	// Origin берётся из тех же deps, что уехали в драйверы: uid у процесса
	// один, и FR-38 проверяется по нему дважды — в приёмнике драйвера и в
	// Core.Consume. Два независимых присваивания могли бы разъехаться, и
	// разъезд был бы виден только двойной доставкой в бою.
	core := push.New(push.Options{
		Store:       st,
		Bus:         bs,
		Presence:    pr,
		Hub:         connections,
		Origin:      deps.Origin,
		Limits:      cfg.Limits,
		ServerStats: process.JSON,
		Counters:    counters,
		Logger:      logger,
	})

	tenants, closeTenants, err := loadTenants(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeTenants(logger)

	tr, err := transport.New(transport.Options{
		Core:           core,
		Tenants:        tenants,
		Paths:          cfg.Paths,
		TrustedProxies: cfg.Security.TrustedProxies,
		Counters:       counters,
		Logger:         logger,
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

	listeners, err := listen(cfg.Listeners)
	if err != nil {
		return err
	}

	// Первая запись о процессе уходит в реестр до того, как слушатели начнут
	// отвечать, а не с первым тиком цикла: иначе /server-stat/ первые две
	// минуты показывал бы кластер без этого процесса (FR-40, cluster.js:88).
	// Отказ публикации
	// старт не валит — присутствие может быть недоступно временно, а
	// обслуживать клиентов процесс обязан и в это время (NFR-13).
	if err := process.Publish(ctx); err != nil {
		logger.Error("первая запись процесса не опубликована", slog.Any("error", err))
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Фоновые циклы процесса: приём с шины, сборка мусора и — когда арендаторы
	// приходят из БД — их перезагрузка. Все живут своим контекстом, чтобы
	// остановиться и при плановом сигнале, и при отказе слушателя.
	background, stopBackground := context.WithCancel(ctx)
	defer stopBackground()

	var workers sync.WaitGroup
	workers.Add(3)
	go func() {
		defer workers.Done()
		if err := core.Consume(background); err != nil {
			logger.Error("приём с шины прекращён", slog.Any("error", err))
		}
	}()
	go func() {
		defer workers.Done()
		collectGarbage(background, st, gcInterval, logger)
	}()
	go func() {
		defer workers.Done()
		publishStats(background, process, cfg.Limits.OnlineTTL.Duration(), logger)
	}()
	if cfg.Tenants.Source != config.TenantSourceConfig {
		workers.Add(1)
		go func() {
			defer workers.Done()
			reloadTenants(background, tenants, cfg.Tenants.ReloadInterval.Duration(), logger)
		}()
	}

	// Контекст запросов отменяется первым делом на остановке: http.Server.Shutdown
	// закрывает слушатели и ждёт возврата обработчиков, но контексты запросов не
	// трогает, а long-polling держит соединение до сорока секунд — дольше
	// server.shutdown_timeout. Через BaseContext отмена доходит до каждого
	// запроса, и припаркованный опрос отвечает немедленно. Рассылка
	// SERVER_RESTART и пауза перед закрытием — шаг 13 (ADR-0007).
	requests, stopRequests := context.WithCancel(context.Background())
	defer stopRequests()

	servers := make([]*http.Server, len(listeners))
	serveErr := make(chan error, len(listeners))
	for i, ln := range listeners {
		srv := newServer(requests, cfg.Server, logger, handlers[i])
		servers[i] = srv
		logger.Info("слушатель поднят",
			slog.String("address", ln.Addr().String()),
			slog.Any("routes", cfg.Listeners[i].Routes))
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("слушатель %s: %w", ln.Addr().String(), err)
			}
		}()
	}

	logger.Info("процесс запущен",
		slog.String("version", version.String()),
		slog.String("mode", cfg.Server.Mode),
		slog.String("uid", uid),
		slog.String("store", cfg.Store.Name),
		slog.String("bus", cfg.Bus.Name),
		slog.String("presence", cfg.Presence.Name))

	var cause error
	select {
	case <-ctx.Done():
	case cause = <-serveErr:
		logger.Error("отказ слушателя", slog.Any("error", cause))
	}

	stopRequests()
	shutdown(cfg.Server, servers, logger)

	// Порядок остановки значим: сперва прекращаются фоновые циклы, затем
	// дожидаются отложенные записи публикаций (ADR-0004) — и только после
	// этого defer закрывает драйверы, которым эти записи адресованы.
	stopBackground()
	workers.Wait()
	core.Wait()
	return cause
}
