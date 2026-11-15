package sqlite

import (
	"context"
	"database/sql"
	"log/slog"
)

// tenantSchema — таблица арендаторов, которую читает tenant.SQLSource
// (ADR-0012). DDL живёт в драйвере, потому что он диалектно-зависим: у MySQL и
// PostgreSQL он свой (internal/backend/sqldb), а запрос к таблице у всех общий.
//
// Колонки повторяют секцию [[tenant]] конфигурации один в один, кроме двух
// мест. Ключ подписи назван sign_key: key — зарезервированное слово в MySQL, и
// одинаковое имя во всех диалектах дороже дословности. Собственных лимитов у
// записи нет — арендатор из БД наследует общую секцию [limits]: тринадцать
// колонок ради значений, которые в живых установках совпадают с общими,
// усложнили бы ручную правку записи без единого нового свойства.
var tenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id        TEXT    NOT NULL PRIMARY KEY,
		name      TEXT    NOT NULL DEFAULT '',
		sign_key  TEXT    NOT NULL,
		algo      TEXT    NOT NULL DEFAULT '',
		hosts     TEXT    NOT NULL DEFAULT '',
		client_id TEXT    NOT NULL DEFAULT '',
		enabled   INTEGER NOT NULL DEFAULT 1
	) STRICT`,
}

// EnsureTenantSchema приводит таблицу арендаторов к актуальной схеме. Вызов
// идемпотентен и не трогает строки, поэтому его делает и запуск процесса с
// tenants.source ∈ {sql, both}: в пресете standalone базу заводить больше
// некому. log — журнал записи о копии базы перед миграцией (ADR-0072); nil —
// slog.Default().
func EnsureTenantSchema(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	return Migrate(ctx, db, componentTenants, [][]string{tenantSchema}, log)
}

// CheckTenantSchema сверяет версию схемы арендаторов, ничего не меняя:
// открытие базы на чтение таблицу не заводит (ADR-0041).
func CheckTenantSchema(ctx context.Context, db *sql.DB) error {
	return CheckVersion(ctx, db, componentTenants, [][]string{tenantSchema})
}
