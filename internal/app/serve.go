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

func closeDriver(logger *slog.Logger, port string, drv io.Closer) {
	if err := drv.Close(); err != nil {
		logger.Error("драйвер не закрылся", slog.String("port", port), slog.Any("error", err))
	}
}

// sql.DB.Close может ждать запросы без срока, поэтому закрытие ограничено.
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

// Независимые драйверы закрываются параллельно, чтобы один не задержал остальные.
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
			// select выбирает случайно, если срок и закрытие готовы одновременно.
			select {
			case <-done[i]:
			default:
				s.log.Error("драйвер не закрылся в отведённый таймаут", slog.String("port", it.name))
			}
		}
	}
}

func (s *shelf) closeWithin(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s.close(ctx)
}

type liveServers struct {
	early, late []*http.Server
	errs        chan error
}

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

func serve(srv *http.Server, ln net.Listener, errs chan<- error) {
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("слушатель %s: %w", ln.Addr().String(), err)
		}
	}()
}

// WriteTimeout допустим: на служебном слушателе нет long-polling.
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

// Пустой address означает отсутствие слушателя: возвращается nil, nil.
func listenObservability(ctx context.Context, address string) (net.Listener, error) {
	if address == "" {
		return nil, nil
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("служебный слушатель %s: %w", address, privilegedPortHint(address, err))
	}
	return ln, nil
}

// ctx ограничивает разрешение адреса, а не жизнь слушателя.
func listen(ctx context.Context, cfgs []config.Listener, certs *listenerCerts) ([]net.Listener, error) {
	var netCfg net.ListenConfig
	listeners := make([]net.Listener, 0, len(cfgs))
	for i, lc := range cfgs {
		ln, err := netCfg.Listen(ctx, "tcp", lc.Address)
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return nil, fmt.Errorf("слушатель %s: %w", lc.Address, privilegedPortHint(lc.Address, err))
		}
		if tlsConfig := certs.config(i); tlsConfig != nil {
			ln = tls.NewListener(ln, tlsConfig)
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}

// WriteTimeout оборвал бы long-polling (ADR-0007).
// Общий OPTIONS * отключён: оригинал передаёт запрос роутеру
// и отвечает 404 (ADR-0033).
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

// net/http читает сверх MaxHeaderBytes ещё запас буфера.
const headerReadSlop = 4 << 10

// Лимит значений не должен сработать раньше байтового предела:
// оригинал принимал такие заголовки (compatibility/routes.md §1.2).
func headerValueLimit(maxHeaderBytes int) int { return maxHeaderBytes + headerReadSlop }
