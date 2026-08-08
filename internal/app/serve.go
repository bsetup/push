package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"

	"bsetup-push/internal/config"
)

// Лайфсайкл слушателей: открытие адресов, сборка http.Server и остановка.
// Вынесено из run.go по сущности, а не по слою: сборка графа зависимостей и
// обслуживание сети — разные заботы, и растить один файл сверх ~250 строк
// незачем (NFR-03).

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
//
// requests — общий предок контекстов всех запросов слушателя: его отмена
// доходит до припаркованного long-polling и позволяет остановке уложиться в
// server.shutdown_timeout. Он и стоит первым параметром, хотя не является
// контекстом самого вызова: линтер требует такого порядка, а второго контекста
// у функции нет.
func newServer(requests context.Context, cfg config.Server, logger *slog.Logger, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return requests },
		ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
		IdleTimeout:       cfg.IdleTimeout.Duration(),
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}
