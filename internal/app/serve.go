package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"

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

// serve запускает сервер на слушателе. Неожиданный отказ уезжает в errs —
// закрытие по Shutdown отказом не является и молчит.
func serve(srv *http.Server, ln net.Listener, errs chan<- error) {
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("слушатель %s: %w", ln.Addr().String(), err)
		}
	}()
}

// newObservabilityServer собирает http.Server служебного слушателя. Свой, а не
// общий с [[listener]]: таймауты внешнего контракта служебной поверхности не
// подходят — WriteTimeout здесь уместен ровно потому, что long-polling на ней
// не живёт (docs/architecture.md §8).
func newObservabilityServer(cfg config.Config, logger *slog.Logger, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Duration(),
		WriteTimeout:      observabilityWriteTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}

// listenObservability открывает служебный адрес. Пустой адрес означает, что
// служебного слушателя нет вовсе: процесс, которому наблюдаемость не нужна, не
// обязан занимать под неё порт. Занятый адрес — отказ при старте по тому же
// правилу, что и у [[listener]]: тихо остаться без метрик хуже, чем не
// запуститься.
func listenObservability(address string) (net.Listener, error) {
	if address == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("служебный слушатель %s: %w", address, err)
	}
	return ln, nil
}

// listen поднимает все адреса из [[listener]] до начала обслуживания: если
// хоть один занят, процесс отказывает сразу и целиком, а не работает с частью
// слушателей («явный отказ вместо неработающей конфигурации»).
func listen(cfgs []config.Listener) ([]net.Listener, error) {
	// Сертификаты читаются до открытия адресов: слушатель, у которого TLS не
	// поднялся, отвергал бы каждое соединение, и такая конфигурация
	// неработоспособна целиком, а не наполовину.
	tlsConfigs := make([]*tls.Config, len(cfgs))
	for i, lc := range cfgs {
		cfg, err := listenerTLS(lc.TLS)
		if err != nil {
			return nil, fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
		tlsConfigs[i] = cfg
	}

	listeners := make([]net.Listener, 0, len(cfgs))
	for i, lc := range cfgs {
		ln, err := net.Listen("tcp", lc.Address)
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return nil, fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
		if tlsConfigs[i] != nil {
			ln = tls.NewListener(ln, tlsConfigs[i])
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}

// listenerTLS собирает конфигурацию TLS слушателя или nil, если сертификат не
// задан: терминирование TLS необязательно — в bitrix-env его выполняет nginx
// (FR-51). Валидатор конфигурации уже отверг половину пары, поэтому здесь
// достаточно проверить, задана ли она вовсе.
func listenerTLS(cfg config.TLS) (*tls.Config, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("сертификат %s: %w", cfg.CertFile, err)
	}
	// Нижняя граница версии — TLS 1.2. Ключа конфигурации у неё нет: версии
	// ниже небезопасны и в актуальных браузерах отключены, а сертификат в
	// конфиге появляется как раз ради браузера, идущего напрямую.
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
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
//
// Общий обработчик «OPTIONS *» выключен: иначе net/http отвечает на такой
// запрос 200 сам, не показывая его роутеру, а оригинал отдаёт его своему
// роутеру и получает 404 (routing.js:258-269; ADR-0033).
func newServer(requests context.Context, cfg config.Server, logger *slog.Logger, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:                      handler,
		DisableGeneralOptionsHandler: true,
		BaseContext:                  func(net.Listener) context.Context { return requests },
		ReadHeaderTimeout:            cfg.ReadHeaderTimeout.Duration(),
		IdleTimeout:                  cfg.IdleTimeout.Duration(),
		MaxHeaderBytes:               cfg.MaxHeaderBytes,
		ErrorLog:                     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}
