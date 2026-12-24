package sqldb

import (
	"context"
	"fmt"

	"bsetup-push/internal/backend/sqlite"
)

func EnsureTenantSchema(ctx context.Context, db *DB) error {
	if len(db.d.tenantSteps) == 0 {
		return fmt.Errorf(
			"sqldb: таблицу арендаторов на диалекте %s заводит отдельный драйвер", db.d.name)
	}
	return migrate(ctx, db, componentTenants, db.d.tenantSteps, nil)
}

func CheckTenantSchema(ctx context.Context, db *DB) error {
	if db.d.name == DriverSQLite {
		return sqlite.CheckTenantSchema(ctx, db.DB)
	}
	return checkVersion(ctx, db, componentTenants, db.d.tenantSteps)
}
