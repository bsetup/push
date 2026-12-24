package sqlite

import (
	"context"
	"database/sql"
	"log/slog"
)

var tenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id             TEXT    NOT NULL PRIMARY KEY,
		name           TEXT    NOT NULL DEFAULT '',
		sign_key       TEXT    NOT NULL,
		algo           TEXT    NOT NULL DEFAULT '',
		hosts          TEXT    NOT NULL DEFAULT '',
		client_id      TEXT    NOT NULL DEFAULT '',
		enabled        INTEGER NOT NULL DEFAULT 1,
		publish_auth   TEXT    NOT NULL DEFAULT '',
		publish_secret TEXT    NOT NULL DEFAULT ''
	) STRICT`,
}

func EnsureTenantSchema(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	return Migrate(ctx, db, componentTenants, [][]string{tenantSchema}, log)
}

func CheckTenantSchema(ctx context.Context, db *sql.DB) error {
	return CheckVersion(ctx, db, componentTenants, [][]string{tenantSchema})
}
