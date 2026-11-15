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
// пустой ключ подписи и пустой союз арендаторов обязаны валить старт, а не
// проявляться первой несошедшейся подписью (ADR-0006, ADR-0067, NFR-18).
// Недоступная база арендаторов — тоже отказ при старте: процесс, не знающий
// половины порталов, отвечал бы им 4036 без объяснений.
//
// Второе возвращаемое значение закрывает подключение к базе арендаторов, если
// оно открывалось: у источника-конфига закрывать нечего, и вызывающему коду
// незачем про это знать. logger — логгер вызывающего: в него пишут источник
// из таблицы (предупреждения о ключах) и закрыватель базы, поэтому ему
// самому логгер не нужен; `inspect` и `serve` передают каждый свой.
func loadTenants(
	ctx context.Context,
	cfg config.Config,
	access dbAccess,
	logger *slog.Logger,
) (*tenant.Registry, func(), error) {
	var (
		sources []tenant.Source
		closeDB = func() {}
	)
	// source = "sql" означает «вместо [[tenant]]», "both" — «вдобавок к ним»
	// (docs/configuration.md §5).
	if cfg.Tenants.Source != config.TenantSourceSQL {
		sources = append(sources, tenant.NewConfigSource(cfg.TenantList))
	}
	if cfg.Tenants.Source != config.TenantSourceConfig {
		db, err := openTenantDB(ctx, cfg.Tenants.DSN, access)
		if err != nil {
			return nil, nil, fmt.Errorf("арендаторы: %w", err)
		}
		closeDB = func() {
			if err := db.Close(); err != nil {
				logger.Error("закрытие базы арендаторов", slog.Any("error", err))
			}
		}
		sources = append(sources, tenant.NewSQLSource(db, cfg.Limits, logger))
	}

	registry := tenant.NewRegistry(tenant.DefaultFromConfig(cfg), sources...)
	if err := registry.Reload(ctx); err != nil {
		closeDB()
		return nil, nil, fmt.Errorf("арендаторы: %w", err)
	}
	return registry, closeDB, nil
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
// запрос к таблице у всех общий (docs/configuration.md §5).
func openTenantDB(ctx context.Context, dsn string, access dbAccess) (*sql.DB, error) {
	if sqldb.Dialect(dsn) == sqldb.DriverSQLite {
		open, ensure := sqlite.Open, sqlite.EnsureTenantSchema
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

// reloadTenants перечитывает источники арендаторов раз в
// tenants.reload_interval: запись правят на работающем процессе, и перезапуск
// ради нового портала был бы простоем. Отказ загрузки цикл не прекращает и
// действующий снимок не трогает — база может быть недоступна временно, а
// таблица — опустошена по ошибке (пустой союз реестр отвергает, ADR-0067), и
// обслуживать известных арендаторов процесс обязан и в это время.
func reloadTenants(
	ctx context.Context,
	registry *tenant.Registry,
	interval time.Duration,
	metrics *stats.Metrics,
	logger *slog.Logger,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := reloadWithin(ctx, registry, interval); err != nil && ctx.Err() == nil {
				metrics.DriverFailed(stats.DriverTenants, tenantsOpReload)
				logger.Error("перезагрузка арендаторов не удалась", slog.Any("error", err))
			}
		}
	}
}

// reloadWithin перечитывает источники не дольше одного периода. Без общего
// срока чтение таблицы, не получившее ответа (у MySQL — до ReadTimeout пула,
// 30 с, у PostgreSQL при обрыве сети — без срока), держало бы цикл молча: ни
// записи, ни счётчика, а правки таблицы не доходили бы до процесса.
// Перезагрузка, не уложившаяся до следующей по расписанию, ту всё равно
// пропустила бы — она и есть отказ.
func reloadWithin(ctx context.Context, registry *tenant.Registry, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return registry.Reload(ctx)
}
