package config

// Допустимые значения перечислимых ключей. Это единственный источник правды по
// именам драйверов: таблица фабрик в internal/app обязана иметь ровно эти
// ключи, и совпадение проверяется отдельным тестом (NFR-09).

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

// Способы защиты публикации арендатора обычного режима (ADR-0075).
const (
	PublishAuthNetwork = "network"
	PublishAuthBasic   = "basic"
)

const (
	TenantSourceConfig = "config"
	TenantSourceSQL    = "sql"
	TenantSourceBoth   = "both"
)

// StoreDrivers, BusDrivers и PresenceDrivers перечисляют драйверы, допустимые
// для каждого порта (docs/configuration.md §5).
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

// driversRequiringDSN — драйверы, которым строка подключения необходима: без
// неё они не могут открыть соединение (docs/configuration.md §7).
var driversRequiringDSN = map[string]map[string]bool{
	"store":    {DriverSQLite: true, DriverRedis: true, DriverMySQL: true, DriverPostgres: true},
	"bus":      {DriverRedis: true},
	"presence": {DriverRedis: true, DriverSQL: true},
}

// modePresets — умолчания драйверов по режиму (слой 2 приоритета,
// docs/configuration.md §6). Применяются только к тем трём ключам, которые не
// заданы в файле явно.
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

// cloudPaths — пути маршрутов по умолчанию облачного режима (ADR-0076):
// портал склеивает адреса строкой от корня — https://<shared_server_address>/pub/.
// Подставляются, как пресет режима, только ключам, не заданным явно.
var cloudPaths = Paths{Sub: "/sub/", SubWS: "/subws/", Pub: "/pub/", Rest: "/rest/"}
