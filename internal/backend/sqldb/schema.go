package sqldb

// utf8mb4_0900_bin различает регистр, диакритику и конечные пробелы.

const mysqlTable = ` ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`

const (
	mysqlVersionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
		component VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		version   INT NOT NULL,
		PRIMARY KEY (component)
	)` + mysqlTable

	postgresVersionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
		component TEXT    NOT NULL PRIMARY KEY,
		version   INTEGER NOT NULL
	)`
)

var mysqlStoreSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   VARCHAR(190) NOT NULL,
		last_sec BIGINT       NOT NULL,
		counter  BIGINT       NOT NULL,
		PRIMARY KEY (tenant)
	)` + mysqlTable,

	// MEDIUMBLOB не вмещает максимальный payload вместе с метаданными.
	`CREATE TABLE IF NOT EXISTS messages (
		tenant     VARCHAR(190) NOT NULL,
		mid        CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		body       LONGBLOB     NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, mid),
		KEY messages_expires_at (expires_at)
	)` + mysqlTable,

	// Индекс mid избавляет GC от полного прохода с блокировками (ADR-0036).
	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  VARCHAR(190) NOT NULL,
		public  TINYINT      NOT NULL,
		channel CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		mid     CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid),
		KEY channel_index_mid (mid)
	)` + mysqlTable,

	`CREATE TABLE IF NOT EXISTS channel_activity (
		tenant   VARCHAR(190) NOT NULL,
		public   TINYINT      NOT NULL,
		channel  CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		last_mid CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY (tenant, public, channel),
		KEY channel_activity_last_mid (last_mid)
	)` + mysqlTable,
}

var postgresStoreSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   TEXT   NOT NULL PRIMARY KEY,
		last_sec BIGINT NOT NULL,
		counter  BIGINT NOT NULL
	)`,

	`CREATE TABLE IF NOT EXISTS messages (
		tenant     TEXT   NOT NULL,
		mid        TEXT   COLLATE "C" NOT NULL,
		body       BYTEA  NOT NULL,
		expires_at BIGINT NOT NULL,
		PRIMARY KEY (tenant, mid)
	)`,

	`CREATE INDEX IF NOT EXISTS messages_expires_at ON messages (expires_at)`,

	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  TEXT     NOT NULL,
		public  SMALLINT NOT NULL,
		channel TEXT     NOT NULL,
		mid     TEXT     COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid)
	)`,

	`CREATE INDEX IF NOT EXISTS channel_index_mid ON channel_index (mid)`,

	`CREATE TABLE IF NOT EXISTS channel_activity (
		tenant   TEXT     NOT NULL,
		public   SMALLINT NOT NULL,
		channel  TEXT     NOT NULL,
		last_mid TEXT     COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant, public, channel)
	)`,

	`CREATE INDEX IF NOT EXISTS channel_activity_last_mid ON channel_activity (last_mid)`,
}

var mysqlPresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     VARCHAR(190) NOT NULL,
		kind       CHAR(1)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		channel    CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, kind, channel),
		KEY presence_marks_expires_at (expires_at)
	)` + mysqlTable,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   VARCHAR(190) NOT NULL,
		at    BIGINT       NOT NULL,
		stats MEDIUMTEXT   NOT NULL,
		PRIMARY KEY (uid)
	)` + mysqlTable,
}

var postgresPresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     TEXT   NOT NULL,
		kind       TEXT   NOT NULL,
		channel    TEXT   NOT NULL,
		expires_at BIGINT NOT NULL,
		PRIMARY KEY (tenant, kind, channel)
	)`,

	`CREATE INDEX IF NOT EXISTS presence_marks_expires_at ON presence_marks (expires_at)`,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   TEXT   NOT NULL PRIMARY KEY,
		at    BIGINT NOT NULL,
		stats TEXT   NOT NULL
	)`,
}

var sqlitePresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     TEXT    NOT NULL,
		kind       TEXT    NOT NULL,
		channel    TEXT    NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (tenant, kind, channel)
	) STRICT`,

	`CREATE INDEX IF NOT EXISTS presence_marks_expires_at ON presence_marks (expires_at)`,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   TEXT    NOT NULL PRIMARY KEY,
		at    INTEGER NOT NULL,
		stats TEXT    NOT NULL
	) STRICT`,
}

// sign_key: key зарезервирован MySQL, а имена одинаковы во всех диалектах.
var mysqlTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id             VARCHAR(190)  NOT NULL,
		name           VARCHAR(255)  NOT NULL DEFAULT '',
		sign_key       VARCHAR(255)  NOT NULL,
		algo           VARCHAR(32)   NOT NULL DEFAULT '',
		hosts          VARCHAR(1000) NOT NULL DEFAULT '',
		client_id      VARCHAR(190)  NOT NULL DEFAULT '',
		enabled        TINYINT       NOT NULL DEFAULT 1,
		publish_auth   VARCHAR(255)  NOT NULL DEFAULT '',
		publish_secret VARCHAR(255)  NOT NULL DEFAULT '',
		PRIMARY KEY (id)
	)` + mysqlTable,
}

var postgresTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id             TEXT     NOT NULL PRIMARY KEY,
		name           TEXT     NOT NULL DEFAULT '',
		sign_key       TEXT     NOT NULL,
		algo           TEXT     NOT NULL DEFAULT '',
		hosts          TEXT     NOT NULL DEFAULT '',
		client_id      TEXT     NOT NULL DEFAULT '',
		enabled        SMALLINT NOT NULL DEFAULT 1,
		publish_auth   TEXT     NOT NULL DEFAULT '',
		publish_secret TEXT     NOT NULL DEFAULT ''
	)`,
}
