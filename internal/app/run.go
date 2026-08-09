// Package app — DI-корень bsetup-pushd: сборка графа зависимостей по
// конфигурации, лайфсайкл процесса от старта до graceful shutdown, логгер
// процесса и uid процесса. Таблицы фабрик драйверов трёх портов живут здесь же
// (ADR-0003). Логгер запроса с request_id принадлежит транспорту — его
// единственный производитель, middleware на входе в обработчик
// (docs/development.md §4).
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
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

	// Origin берётся из тех же deps, что уехали в драйверы: uid у процесса
	// один, и FR-38 проверяется по нему дважды — в приёмнике драйвера и в
	// Core.Consume. Два независимых присваивания могли бы разъехаться, и
	// разъезд был бы виден только двойной доставкой в бою.
	core := push.New(push.Options{
		Store:    st,
		Bus:      bs,
		Presence: pr,
		Origin:   deps.Origin,
		Limits:   cfg.Limits,
		Logger:   logger,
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

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Фоновые циклы процесса: приём с шины, сборка мусора и — когда арендаторы
	// приходят из БД — их перезагрузка. Все живут своим контекстом, чтобы
	// остановиться и при плановом сигнале, и при отказе слушателя.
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

// loadTenants собирает реестр арендаторов и загружает его до открытия портов:
// пустой ключ подписи обязан валить старт, а не проявляться первой несошедшейся
// подписью (ADR-0006, NFR-18). Недоступная база арендаторов — тоже отказ при
// старте: процесс, не знающий половины порталов, отвечал бы им 4036 без
// объяснений.
//
// Второе возвращаемое значение закрывает подключение к базе арендаторов, если
// оно открывалось: у источника-конфига закрывать нечего, и вызывающему коду
// незачем про это знать.
func loadTenants(ctx context.Context, cfg config.Config) (*tenant.Registry, func(*slog.Logger), error) {
	var (
		sources []tenant.Source
		closeDB = func(*slog.Logger) {}
	)
	// source = "sql" означает «вместо [[tenant]]», "both" — «вдобавок к ним»
	// (docs/configuration.md §5).
	if cfg.Tenants.Source != config.TenantSourceSQL {
		sources = append(sources, tenant.NewConfigSource(cfg.TenantList))
	}
	if cfg.Tenants.Source != config.TenantSourceConfig {
		db, err := openTenantDB(ctx, cfg.Tenants.DSN)
		if err != nil {
			return nil, nil, fmt.Errorf("арендаторы: %w", err)
		}
		closeDB = func(logger *slog.Logger) {
			if err := db.Close(); err != nil {
				logger.Error("закрытие базы арендаторов", slog.Any("error", err))
			}
		}
		sources = append(sources, tenant.NewSQLSource(db, cfg.Limits))
	}

	registry := tenant.NewRegistry(tenant.DefaultFromConfig(cfg), sources...)
	if err := registry.Reload(ctx); err != nil {
		closeDB(slog.Default())
		return nil, nil, fmt.Errorf("арендаторы: %w", err)
	}
	return registry, closeDB, nil
}

// openTenantDB открывает базу арендаторов и приводит таблицу к схеме. Путь к
// файлу обслуживает драйвер sqlite, сетевые адреса — sqldb: DDL диалектно
// зависим и принадлежит драйверу, а запрос к таблице у всех общий
// (docs/configuration.md §5).
func openTenantDB(ctx context.Context, dsn string) (*sql.DB, error) {
	if sqldb.Dialect(dsn) == sqldb.DriverSQLite {
		db, err := sqlite.Open(ctx, dsn)
		if err != nil {
			return nil, err
		}
		if err := sqlite.EnsureTenantSchema(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}

	handle, err := sqldb.Open(ctx, sqldb.Dialect(dsn), dsn)
	if err != nil {
		return nil, err
	}
	if err := sqldb.EnsureTenantSchema(ctx, handle); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return handle.DB, nil
}

// reloadTenants перечитывает источники арендаторов раз в
// tenants.reload_interval: запись правят на работающем процессе, и перезапуск
// ради нового портала был бы простоем. Отказ загрузки цикл не прекращает и
// действующий снимок не трогает — база может быть недоступна временно, а
// обслуживать известных арендаторов процесс обязан и в это время.
func reloadTenants(ctx context.Context, registry *tenant.Registry, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := registry.Reload(ctx); err != nil && ctx.Err() == nil {
				logger.Error("перезагрузка арендаторов не удалась", slog.Any("error", err))
			}
		}
	}
}
