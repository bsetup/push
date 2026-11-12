package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"bsetup-push/internal/config"
)

// Лайфсайкл слушателей: открытие адресов, сборка http.Server и остановка.
// Вынесено из run.go по сущности, а не по слою: сборка графа зависимостей и
// обслуживание сети — разные заботы, и растить один файл сверх ~250 строк
// незачем (NFR-03).

// closeDriver закрывает драйвер порта. Неудача закрытия — запись в лог, а не
// смена кода выхода. Им закрывает свои драйверы inspect; serve закрывает их
// в сроке остановки (shelf).
func closeDriver(logger *slog.Logger, port string, drv io.Closer) {
	if err := drv.Close(); err != nil {
		logger.Error("драйвер не закрылся", slog.String("port", port), slog.Any("error", err))
	}
}

// shelf — то, что процесс закрывает на выходе: драйверы портов и база
// арендаторов. Закрытие идёт в сроке остановки и до записи «остановка
// завершена» (П4-04): sql.DB.Close ждёт начатые запросы, и драйвер за
// полуоткрытым TCP держал бы процесс без срока. Неудача закрытия — запись в
// лог, а не смена кода выхода: остановка остаётся плановой (FR-47).
type shelf struct {
	log    *slog.Logger
	items  []shelved
	closed bool
}

type shelved struct {
	name  string
	close func() error
}

func (s *shelf) put(name string, closeFn func() error) {
	s.items = append(s.items, shelved{name: name, close: closeFn})
}

// close закрывает всё разом и ждёт не дольше ctx: драйверы друг от друга не
// зависят, и зависший не должен оставлять незакрытыми остальных. Повторный
// вызов ничего не делает.
func (s *shelf) close(ctx context.Context) {
	if s == nil || s.closed {
		return
	}
	s.closed = true

	done := make([]chan struct{}, len(s.items))
	for i, it := range s.items {
		done[i] = make(chan struct{})
		go func() {
			defer close(done[i])
			if err := it.close(); err != nil {
				s.log.Error("драйвер не закрылся", slog.String("port", it.name), slog.Any("error", err))
			}
		}()
	}
	for i, it := range s.items {
		select {
		case <-done[i]:
		case <-ctx.Done():
			// Срок вышел, пока ждали зависшего соседа: закрывшийся к этому
			// моменту драйвер отказом не считается — select из двух готовых
			// случаев выбирает наугад.
			select {
			case <-done[i]:
			default:
				s.log.Error("драйвер не закрылся в отведённый таймаут", slog.String("port", it.name))
			}
		}
	}
}

// closeWithin закрывает всё в сроке timeout: так закрывается собранное при
// отказе старта, у которого общего срока остановки ещё нет.
func (s *shelf) closeWithin(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s.close(ctx)
}

// liveServers — поднятые серверы процесса, разделённые по шагу остановки, и
// канал их неожиданных отказов.
type liveServers struct {
	early, late []*http.Server
	errs        chan error
}

// startServers поднимает служебный слушатель и [[listener]]. Слушатели
// делятся на закрываемые первым шагом остановки и закрываемые вместе с
// отменой запросов: слушатель с маршрутом pub принимает публикации портала до
// конца паузы — подписчики ещё подключены, и сообщение, опубликованное в
// паузе, доходит до них (П4-05).
func startServers(requests context.Context, cfg config.Config, logger *slog.Logger, errs serverErrors,
	observer http.Handler, serviceListener net.Listener, listeners []net.Listener, handlers []http.Handler) liveServers {
	up := liveServers{errs: make(chan error, len(listeners)+1)}
	if serviceListener != nil {
		srv := newObservabilityServer(cfg.Server, errs.errorLog(serviceListener.Addr().String()), observer)
		up.early = append(up.early, srv)
		logger.Info("служебный слушатель поднят",
			slog.String("address", serviceListener.Addr().String()),
			slog.Bool("pprof", cfg.Observability.PprofEnabled))
		serve(srv, serviceListener, up.errs)
	}

	for i, ln := range listeners {
		srv := newServer(requests, cfg.Server, errs.errorLog(ln.Addr().String()), handlers[i])
		if slices.Contains(cfg.Listeners[i].Routes, config.RoutePub) {
			up.late = append(up.late, srv)
		} else {
			up.early = append(up.early, srv)
		}
		logger.Info("слушатель поднят",
			slog.String("address", ln.Addr().String()),
			slog.Any("routes", cfg.Listeners[i].Routes))
		serve(srv, ln, up.errs)
	}
	return up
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
// общий с [[listener]]: WriteTimeout здесь уместен ровно потому, что
// long-polling на служебной поверхности не живёт (docs/architecture.md §8).
// Остальные пределы — те же, что у [[listener]], из [server]: соединение,
// оставленное открытым после ответа, без IdleTimeout держалось бы без срока,
// а заголовки без MaxHeaderBytes принимались бы до мегабайта. Своих ключей у
// служебного слушателя нет — эти три не зависят от того, что за ними
// обслуживается. Число строк заголовков — умолчание net/http (500, Go 1.27):
// служебная поверхность — не контракт клиента оригинала, её запросы шлют
// Prometheus, пробы и эксплуатант.
func newObservabilityServer(cfg config.Server, errorLog *log.Logger, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
		IdleTimeout:       cfg.IdleTimeout.Duration(),
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		WriteTimeout:      observabilityWriteTimeout,
		ErrorLog:          errorLog,
	}
}

// listenObservability открывает служебный адрес. Пустой адрес означает, что
// служебного слушателя нет вовсе: процесс, которому наблюдаемость не нужна, не
// обязан занимать под неё порт. Занятый адрес — отказ при старте по тому же
// правилу, что и у [[listener]]: тихо остаться без метрик хуже, чем не
// запуститься.
func listenObservability(ctx context.Context, address string) (net.Listener, error) {
	if address == "" {
		return nil, nil
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("служебный слушатель %s: %w", address, err)
	}
	return ln, nil
}

// listen поднимает все адреса из [[listener]] до начала обслуживания: если
// хоть один занят, процесс отказывает сразу и целиком, а не работает с частью
// слушателей («явный отказ вместо неработающей конфигурации»). ctx ограничивает
// разрешение адреса, а не жизнь слушателя (net.ListenConfig.Listen).
func listen(ctx context.Context, cfgs []config.Listener) ([]net.Listener, error) {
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

	var netCfg net.ListenConfig
	listeners := make([]net.Listener, 0, len(cfgs))
	for i, lc := range cfgs {
		ln, err := netCfg.Listen(ctx, "tcp", lc.Address)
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
//
// Заголовки ограничены только байтами (headerValueLimit).
func newServer(requests context.Context, cfg config.Server, errorLog *log.Logger, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:                      handler,
		DisableGeneralOptionsHandler: true,
		BaseContext:                  func(net.Listener) context.Context { return requests },
		ReadHeaderTimeout:            cfg.ReadHeaderTimeout.Duration(),
		IdleTimeout:                  cfg.IdleTimeout.Duration(),
		MaxHeaderBytes:               cfg.MaxHeaderBytes,
		MaxHeaderValueCount:          headerValueLimit(cfg.MaxHeaderBytes),
		ErrorLog:                     errorLog,
	}
}

// headerReadSlop — запас буфера, который net/http читает сверх MaxHeaderBytes
// (docs/configuration.md, server.max_header_bytes).
const headerReadSlop = 4 << 10

// headerValueLimit — предел числа значений заголовков клиентского слушателя.
// С Go 1.27 net/http по умолчанию отвергает 431 запрос больше чем с 500
// строками заголовков (http.DefaultMaxHeaderValueCount), даже уложившийся в
// server.max_header_bytes, а Node такой запрос принимал (compatibility.md §1.2,
// СК-603). Каждое значение занимает в прочитанном хотя бы байт, а прочитать
// net/http даёт не больше предела байтов с запасом буфера, — так что предел
// числа не срабатывает раньше байтового: решают байты, как до Go 1.27.
func headerValueLimit(maxHeaderBytes int) int { return maxHeaderBytes + headerReadSlop }
