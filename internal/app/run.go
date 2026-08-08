// Package app — DI-корень bsetup-pushd: сборка графа зависимостей по
// конфигурации, лайфсайкл процесса от старта до graceful shutdown, логгер,
// request_id в контексте и uid процесса. Таблицы фабрик драйверов трёх портов
// живут здесь же (ADR-0003); сами драйверы появляются с шага 4.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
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
	deps := driverDeps{Limits: cfg.Limits, Logger: logger}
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

	core := push.New(push.Options{
		Store:    st,
		Bus:      bs,
		Presence: pr,
		Origin:   uid,
		Limits:   cfg.Limits,
		Logger:   logger,
	})

	listeners, err := listen(cfg.Listeners)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Фоновые циклы процесса: приём с шины и сборка мусора. Оба живут своим
	// контекстом, чтобы остановиться и при плановом сигнале, и при отказе
	// слушателя.
	background, stopBackground := context.WithCancel(ctx)
	defer stopBackground()

	var workers sync.WaitGroup
	workers.Add(2)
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

	servers := make([]*http.Server, len(listeners))
	serveErr := make(chan error, len(listeners))
	for i, ln := range listeners {
		srv := newServer(cfg.Server, logger)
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

	shutdown(cfg.Server, servers, logger)

	// Порядок остановки значим: сперва прекращаются фоновые циклы, затем
	// дожидаются отложенные записи публикаций (ADR-0004) — и только после
	// этого defer закрывает драйверы, которым эти записи адресованы.
	stopBackground()
	workers.Wait()
	core.Wait()
	return cause
}

// closeDriver закрывает драйвер порта на остановке. Неудача закрытия — запись
// в лог, а не смена кода выхода: остановка остаётся плановой (FR-47).
func closeDriver(logger *slog.Logger, port string, drv io.Closer) {
	if err := drv.Close(); err != nil {
		logger.Error("драйвер не закрылся", slog.String("port", port), slog.Any("error", err))
	}
}

// shutdown останавливает все слушатели в пределах server.shutdown_timeout.
// Не уложившийся в таймаут слушатель — ошибка в лог, а не смена кода выхода:
// остановка остаётся плановой (FR-47).
func shutdown(cfg config.Server, servers []*http.Server, logger *slog.Logger) {
	logger.Info("остановка начата", slog.Duration("timeout", cfg.ShutdownTimeout.Duration()))
	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout.Duration())
	defer cancel()

	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Shutdown(ctx); err != nil {
				logger.Error("слушатель не остановился в отведённый таймаут", slog.Any("error", err))
			}
		}()
	}
	wg.Wait()
	logger.Info("остановка завершена")
}

// listen поднимает все адреса из [[listener]] до начала обслуживания: если
// хоть один занят, процесс отказывает сразу и целиком, а не работает с частью
// слушателей («явный отказ вместо неработающей конфигурации»).
func listen(cfgs []config.Listener) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(cfgs))
	for _, lc := range cfgs {
		ln, err := net.Listen("tcp", lc.Address)
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return nil, fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}

// newServer собирает http.Server слушателя с таймаутами из [server].
// WriteTimeout не задаётся сознательно, и появиться он не должен: таймаут
// ограничивает весь цикл записи ответа и оборвал бы long-polling, который
// держит соединение открытым до 40 секунд (architecture.md §8).
func newServer(cfg config.Server, logger *slog.Logger) *http.Server {
	return &http.Server{
		// Маршрутов до шага 6 нет: роутер по [paths] приходит вместе с
		// транспортом, пока любой запрос получает 404.
		Handler:           http.NotFoundHandler(),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
		IdleTimeout:       cfg.IdleTimeout.Duration(),
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}
