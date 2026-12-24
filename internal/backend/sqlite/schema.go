package sqlite

const (
	componentStore   = "store"
	componentTenants = "tenants"
)

var storeSteps = [][]string{storeSchema}

// Текстовый mid сортируется в хронологическом порядке (FR-27).
var storeSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   TEXT    NOT NULL PRIMARY KEY,
		last_sec INTEGER NOT NULL,
		counter  INTEGER NOT NULL
	) STRICT`,

	`CREATE TABLE IF NOT EXISTS messages (
		tenant     TEXT    NOT NULL,
		mid        TEXT    NOT NULL,
		body       BLOB    NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (tenant, mid)
	) STRICT`,

	`CREATE INDEX IF NOT EXISTS messages_expires_at ON messages (expires_at)`,

	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  TEXT    NOT NULL,
		public  INTEGER NOT NULL,
		channel TEXT    NOT NULL,
		mid     TEXT    NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid)
	) STRICT`,
}
