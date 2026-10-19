package sqldb

import (
	"context"
	"fmt"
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
