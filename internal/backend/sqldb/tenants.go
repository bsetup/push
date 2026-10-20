package sqldb

import (
	"context"
	"fmt"

	"bsetup-push/internal/backend/sqlite"
)

// EnsureTenantSchema приводит таблицу арендаторов к актуальной схеме. Вызов
// идемпотентен и не трогает строки, поэтому его делает и запуск процесса с
// tenants.source ∈ {sql, both}: базу арендаторов заводить больше некому.
//
// Таблицу на файле SQLite заводит драйвер sqlite (шаг 4): она у него уже есть,
// и второе описание одной и той же таблицы разъехалось бы при первой правке.
func EnsureTenantSchema(ctx context.Context, db *DB) error {
	if len(db.d.tenantSteps) == 0 {
		return fmt.Errorf(
			"sqldb: таблицу арендаторов на диалекте %s заводит отдельный драйвер", db.d.name)
	}
	return migrate(ctx, db, componentTenants, db.d.tenantSteps)
}

// CheckTenantSchema сверяет версию схемы арендаторов, ничего не меняя: так
// базу арендаторов открывает inspect (ADR-0041). Таблицу на файле SQLite
// сверяет драйвер sqlite — по той же причине, по которой он её и заводит.
func CheckTenantSchema(ctx context.Context, db *DB) error {
	if db.d.name == DriverSQLite {
		return sqlite.CheckTenantSchema(ctx, db.DB)
	}
	return checkVersion(ctx, db, componentTenants, db.d.tenantSteps)
}
