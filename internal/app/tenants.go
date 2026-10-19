package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// tenantsOpReload — имя перезагрузки арендаторов в счётчике отказов драйверов.
// Портом источник арендаторов не является, но отказывает так же молча (NFR-13).
const tenantsOpReload = "reload"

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
		db, err := sqlite.Open(ctx, dsn, sqlite.Pool{})
		if err != nil {
			return nil, err
		}
		if err := sqlite.EnsureTenantSchema(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}

	handle, err := sqldb.Open(ctx, sqldb.Dialect(dsn), dsn, sqldb.Pool{})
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
func reloadTenants(ctx context.Context, registry *tenant.Registry, interval time.Duration, metrics *stats.Metrics, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := registry.Reload(ctx); err != nil && ctx.Err() == nil {
				metrics.DriverFailed(stats.DriverTenants, tenantsOpReload)
				logger.Error("перезагрузка арендаторов не удалась", slog.Any("error", err))
			}
		}
	}
}
