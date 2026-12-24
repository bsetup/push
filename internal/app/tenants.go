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

const tenantsOpReload = "reload"

// Недоступная база арендаторов делает запуск недостоверным (ADR-0067).
func loadTenants(ctx context.Context, cfg config.Config, access dbAccess, logger *slog.Logger) (tenantSet, error) {
	set := tenantSet{close: func() {}}
	var sources []tenant.Source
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

type tenantSet struct {
	registry *tenant.Registry

	listed *tenant.ConfigSource
	close  func()
}

type dbAccess bool

const (
	readWrite dbAccess = false
	readOnly  dbAccess = true
)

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
