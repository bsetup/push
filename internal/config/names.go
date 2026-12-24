package config

// Имена драйверов совпадают с таблицами фабрик internal/app (NFR-09).

const (
	ModeStandalone = "standalone"
	ModeSingle     = "single"
	ModeCluster    = "cluster"
)

const (
	RouteSub  = "sub"
	RoutePub  = "pub"
	RouteRest = "rest"
)

const (
	DriverMemory   = "memory"
	DriverSQLite   = "sqlite"
	DriverRedis    = "redis"
	DriverMySQL    = "mysql"
	DriverPostgres = "postgres"
	DriverLocal    = "local"
	DriverSQL      = "sql"
)

const (
	PublishAuthNetwork = "network"
	PublishAuthBasic   = "basic"
)

const (
	TenantSourceConfig = "config"
	TenantSourceSQL    = "sql"
	TenantSourceBoth   = "both"
)

var (
	Modes           = []string{ModeStandalone, ModeSingle, ModeCluster}
	Routes          = []string{RouteSub, RoutePub, RouteRest}
	StoreDrivers    = []string{DriverMemory, DriverSQLite, DriverRedis, DriverMySQL, DriverPostgres}
	BusDrivers      = []string{DriverLocal, DriverRedis}
	PresenceDrivers = []string{DriverMemory, DriverRedis, DriverSQL}
	TenantSources   = []string{TenantSourceConfig, TenantSourceSQL, TenantSourceBoth}
	PublishAuths    = []string{PublishAuthNetwork, PublishAuthBasic}
	LogLevels       = []string{"debug", "info", "warn", "error"}
	LogFormats      = []string{"text", "json"}
	SignAlgos       = []string{"sha1", "sha256", "sha384", "sha512"}
)

var driversRequiringDSN = map[string]map[string]bool{
	"store":    {DriverSQLite: true, DriverRedis: true, DriverMySQL: true, DriverPostgres: true},
	"bus":      {DriverRedis: true},
	"presence": {DriverRedis: true, DriverSQL: true},
}

var modePresets = map[string]struct{ Store, Bus, Presence string }{
	ModeStandalone: {Store: DriverSQLite, Bus: DriverLocal, Presence: DriverMemory},
	ModeSingle:     {Store: DriverSQLite, Bus: DriverRedis, Presence: DriverRedis},
	ModeCluster:    {Store: DriverRedis, Bus: DriverRedis, Presence: DriverRedis},
}

func oneOf(v string, allowed []string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// Облачный портал склеивает адреса от корня (ADR-0076).
var cloudPaths = Paths{Sub: "/sub/", SubWS: "/subws/", Pub: "/pub/", Rest: "/rest/"}
