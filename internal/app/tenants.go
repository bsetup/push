package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// tenantsOpReload — имя перезагрузки арендаторов в счётчике отказов драйверов.
// Источник арендаторов не порт, но отказывает так же, и молчать об этом нельзя
// (NFR-13).
const tenantsOpReload = "reload"

// loadTenants собирает реестр арендаторов и загружает его до открытия портов:
// пустой ключ подписи и пустой союз арендаторов обязаны валить старт, а не
// проявляться первой несошедшейся подписью (ADR-0006, ADR-0067, NFR-18).
// Недоступная база арендаторов — тоже отказ при старте: процесс, не знающий
// половины порталов, отвечал бы им 4036 без объяснений.
//
// logger — логгер вызывающего, inspect и serve передают каждый свой: в него
// пишут источник из таблицы (предупреждения о ключах), реестр (достижимость
// арендаторов, FR-64) и закрытие базы.
func loadTenants(ctx context.Context, cfg config.Config, access dbAccess, logger *slog.Logger) (tenantSet, error) {
	set := tenantSet{close: func() {}}
	var sources []tenant.Source
	// source = "sql" означает «вместо [[tenant]]», "both" — «вдобавок к ним»
	// (site/content/docs/configuration/params.md).
	if cfg.Tenants.Source != config.TenantSourceSQL {
		set.listed = tenant.NewConfigSource(cfg.TenantList)
		sources = append(sources, set.listed)
	}
	if cfg.Tenants.Source != config.TenantSourceConfig {
		db, err := openTenantDB(ctx, cfg.Tenants.DSN, access, logger)
		if err != nil {
			return tenantSet{}, fmt.Errorf("арендаторы: %w", err)
		}
		set.close = func() {
			if err := db.Close(); err != nil {
				logger.Error("закрытие базы арендаторов", slog.Any("error", err))
			}
		}
		sources = append(sources, tenant.NewSQLSource(db, cfg.Limits, logger))
	}

	def := tenant.DefaultFromConfig(cfg)
	def.Logger = logger
	set.registry = tenant.NewRegistry(def, sources...)
	if err := set.registry.Reload(ctx); err != nil {
		set.close()
		return tenantSet{}, fmt.Errorf("арендаторы: %w", err)
	}
	return set, nil
}

// tenantSet — реестр арендаторов вместе с тем, что нужно перечитыванию и
// остановке. close закрывает подключение к базе арендаторов, если оно
// открывалось: у источника-конфига закрывать нечего, и вызывающему коду
// незачем про это знать.
type tenantSet struct {
	registry *tenant.Registry
	// listed — источник арендаторов конфигурации; nil при tenants.source =
	// "sql".
	listed *tenant.ConfigSource
	close  func()
}

// dbAccess — как открывается база арендаторов: рантайм заводит таблицу сам,
// inspect только читает (ADR-0041).
type dbAccess bool

const (
	readWrite dbAccess = false
	readOnly  dbAccess = true
)

// openTenantDB открывает базу арендаторов и приводит таблицу к схеме — или, на
// чтение, только сверяет её версию. Путь к файлу обслуживает драйвер sqlite,
// сетевые адреса — sqldb: DDL диалектно зависим и принадлежит драйверу, а
// запрос к таблице у всех общий (site/content/docs/configuration/params.md).
// Запись о копии файла SQLite перед миграцией схемы (ADR-0072) идёт в logger.
func openTenantDB(ctx context.Context, dsn string, access dbAccess, logger *slog.Logger) (*sql.DB, error) {
	if sqldb.Dialect(dsn) == sqldb.DriverSQLite {
		open := sqlite.Open
		ensure := func(ctx context.Context, db *sql.DB) error { return sqlite.EnsureTenantSchema(ctx, db, logger) }
		if access == readOnly {
			open, ensure = sqlite.OpenReadOnly, sqlite.CheckTenantSchema
		}
		db, err := open(ctx, dsn, sqlite.Pool{})
		if err != nil {
			return nil, err
		}
		if err := ensure(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}

	ensure := sqldb.EnsureTenantSchema
	if access == readOnly {
		ensure = sqldb.CheckTenantSchema
	}
	handle, err := sqldb.Open(ctx, sqldb.Dialect(dsn), dsn, sqldb.Pool{ReadOnly: bool(access)})
	if err != nil {
		return nil, err
	}
	if err := ensure(ctx, handle); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return handle.DB, nil
}
