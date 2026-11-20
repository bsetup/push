// Package config разбирает конфигурацию bsetup-pushd: основной TOML-файл и
// фрагменты его include, слитые в одну конфигурацию, и арендаторов из файлов
// [tenants] include; поверх них — переопределения из переменных окружения,
// затем валидация.
//
// Схема ключей, умолчания и правила валидации задокументированы в
// docs/configuration.md — этот пакет обязан ей соответствовать дословно.
package config

import (
	"fmt"
	"time"
)

// Duration — длительность в TOML, записанная строкой вида "5s" или "24h".
// Собственный тип нужен потому, что TOML не имеет типа длительности, а хранить
// её числом секунд означало бы потерять читаемость конфига.
type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("разбор длительности %q: %w", text, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

type Config struct {
	// Include — шаблоны фрагментов основного файла: их читает и сливает с
	// основным LoadFS (docs/configuration.md, «Файлы конфигурации»).
	Include       []string      `toml:"include"`
	Server        Server        `toml:"server"`
	Listeners     []Listener    `toml:"listener"`
	Paths         Paths         `toml:"paths"`
	Security      Security      `toml:"security"`
	Tenants       Tenants       `toml:"tenants"`
	TenantList    []Tenant      `toml:"tenant"`
	Store         Driver        `toml:"store"`
	Bus           Driver        `toml:"bus"`
	Presence      Driver        `toml:"presence"`
	Limits        Limits        `toml:"limits"`
	Log           Log           `toml:"log"`
	Observability Observability `toml:"observability"`

	// files — прочитанные файлы в порядке наложения (Files).
	files []string
}

type Server struct {
	Mode string `toml:"mode"`
	// CloudMode — облачный режим модуля pull (ADR-0076): все арендаторы
	// процесса облачные, публикацию каждого проверяет подпись signature=, а
	// пути по умолчанию — от корня (cloudPaths). Выключен — все обычные
	// (ADR-0075).
	CloudMode         bool     `toml:"cloud_mode"`
	InstanceSuffix    string   `toml:"instance_suffix"`
	ReadHeaderTimeout Duration `toml:"read_header_timeout"`
	// ReadBodyTimeout — срок чтения тела запроса: тело, которое
	// клиент присылает по байту, иначе держало бы обработчик без предела.
	ReadBodyTimeout Duration `toml:"read_body_timeout"`
	IdleTimeout     Duration `toml:"idle_timeout"`
	// MaxHeaderBytes — предел строки запроса и заголовков (http.Server):
	// он же — потолок цены разбора CHANNEL_ID, query и подпротоколов до
	// проверки подписи (ADR-0037, ADR-0061).
	MaxHeaderBytes int `toml:"max_header_bytes"`
	// MaxBufferBytes — предел буфера писателя одного соединения в байтах
	// (ADR-0043): очередь, окно коалесцирования и кадр в записи.
	MaxBufferBytes  int      `toml:"max_buffer_bytes"`
	ShutdownDelay   Duration `toml:"shutdown_delay"`
	ShutdownTimeout Duration `toml:"shutdown_timeout"`
}

type Listener struct {
	Address string   `toml:"address"`
	Routes  []string `toml:"routes"`
	TLS     TLS      `toml:"tls"`
}

type TLS struct {
	CertFile string `toml:"cert_file"`
	KeyFile  string `toml:"key_file"`
}

type Paths struct {
	Sub   string `toml:"sub"`
	SubWS string `toml:"subws"`
	Pub   string `toml:"pub"`
	Rest  string `toml:"rest"`
}

// Security — общие параметры подписи. Ключ подписи у каждого арендатора свой
// ([[tenant]].key), общего нет: арендаторы только явные (ADR-0067). Algo —
// алгоритм арендатора без собственного, TestKey — диагностический ключ всех
// арендаторов (FR-53).
type Security struct {
	Algo           string   `toml:"algo"`
	TrustedProxies []string `toml:"trusted_proxies"`
	TestKey        string   `toml:"test_key"`
}

type Tenants struct {
	// Include — шаблоны файлов арендаторов: их [[tenant]] LoadFS дописывает
	// после арендаторов основного файла (FR-56, «Файлы арендаторов»).
	Include        []string `toml:"include"`
	Source         string   `toml:"source"`
	DSN            string   `toml:"dsn"`
	ReloadInterval Duration `toml:"reload_interval"`
}

// Tenant — арендатор [[tenant]]. KeyFile — абсолютный путь к файлу ключа
// (FR-58, ADR-0069): загрузка кладёт ключ из него в Key, путь остаётся здесь.
// PublishAuth — способ защиты публикации обычного режима (ADR-0075): пусто —
// не объявлен, что допустимо только у единственного арендатора и значит
// network. PublishSecret — пароль Basic, PublishSecretFile — путь к файлу с
// ним: загрузка кладёт секрет из файла в PublishSecret, как ключ из KeyFile.
type Tenant struct {
	ID                string   `toml:"id"`
	Name              string   `toml:"name"`
	Key               string   `toml:"key"`
	KeyFile           string   `toml:"key_file"`
	Algo              string   `toml:"algo"`
	Hosts             []string `toml:"hosts"`
	ClientID          string   `toml:"client_id"`
	Enabled           bool     `toml:"enabled"`
	PublishAuth       string   `toml:"publish_auth"`
	PublishSecret     string   `toml:"publish_secret"`
	PublishSecretFile string   `toml:"publish_secret_file"`
	Limits            Limits   `toml:"limits"`

	// ownLimits — ключи лимитов, заданные самим арендатором в файле или
	// окружением; остальные унаследованы от [limits]. По ним валидатор
	// отличает собственное нарушение от унаследованного (checkLimits), а
	// перечитывание наследует лимиты заново (WithTenantsOf).
	ownLimits map[string]bool
	// origin — файл, объявивший арендатора (Origin).
	origin origin
}

// Driver — секция одного порта: драйвер, адрес и границы работы с сервисом
// за ним. OpTimeout ограничивает одну операцию порта, MaxOpenConns — число
// соединений процесса с сервисом: без них одна зависшая операция держала бы
// горутину издателя без срока, а пул рос бы до «Too many connections» у
// соседей по СУБД. Драйверы без сервиса (memory, local) их не читают. Ноль и
// отрицательное значение отвергает валидатор (checkDrivers); драйвер,
// собранный не из конфигурации, заменяет их своим умолчанием, а не понимает
// как «без предела».
type Driver struct {
	Name         string   `toml:"driver"`
	DSN          string   `toml:"dsn"`
	OpTimeout    Duration `toml:"op_timeout"`
	MaxOpenConns int      `toml:"max_open_conns"`
}

// Limits — секция [limits] и лимиты арендатора tenant[].limits (FR-44).
// MaxConnections и MaxConnectionsPerAddr — места соединений подписки на
// процесс и на адрес клиента, ноль — без предела; у арендатора их нет
// (ADR-0056, processWideLimits).
type Limits struct {
	MaxPayload            int      `toml:"max_payload"`
	MaxMessagesPerRequest int      `toml:"max_messages_per_request"`
	MaxChannelsPerRequest int      `toml:"max_channels_per_request"`
	MaxConnPerChannel     int      `toml:"max_conn_per_channel"`
	MaxConnections        int      `toml:"max_connections"`
	MaxConnectionsPerAddr int      `toml:"max_connections_per_addr"`
	MessageTTL            Duration `toml:"message_ttl"`
	ChannelTTL            Duration `toml:"channel_ttl"`
	OnlineTTL             Duration `toml:"online_ttl"`
	OnlineDelta           Duration `toml:"online_delta"`
	RateLimitEnabled      bool     `toml:"rate_limit_enabled"`
	RateLimitPubRPS       int      `toml:"rate_limit_pub_rps"`
	RateLimitPubBurst     int      `toml:"rate_limit_pub_burst"`
	RateLimitSubRPS       int      `toml:"rate_limit_sub_rps"`
	RateLimitSubBurst     int      `toml:"rate_limit_sub_burst"`
}

type Log struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
	File   string `toml:"file"`
}

type Observability struct {
	Address      string   `toml:"address"`
	PprofEnabled bool     `toml:"pprof_enabled"`
	PprofAllow   []string `toml:"pprof_allow"`
}

// defaults возвращает конфигурацию из умолчаний схемы, нижнего слоя
// (порядок слоёв — в Parse). Слушатель здесь не подставляется: умолчание
// нужно только конфигурации без [[listener]] в файле, и подставляет его
// assemble после разбора файла и до окружения.
func defaults() Config {
	return Config{
		Server: Server{
			Mode:              ModeStandalone,
			ReadHeaderTimeout: Duration(5 * time.Second),
			ReadBodyTimeout:   Duration(30 * time.Second),
			IdleTimeout:       Duration(120 * time.Second),
			MaxHeaderBytes:    64 << 10,
			MaxBufferBytes:    1048576,
			ShutdownDelay:     Duration(5 * time.Second),
			ShutdownTimeout:   Duration(30 * time.Second),
		},
		Paths: Paths{
			Sub:   "/bitrix/sub/",
			SubWS: "/bitrix/subws/",
			Pub:   "/bitrix/pub/",
			Rest:  "/bitrix/rest/",
		},
		Security: Security{Algo: "sha1"},
		Tenants: Tenants{
			Source:         TenantSourceConfig,
			ReloadInterval: Duration(30 * time.Second),
		},
		Store:    defaultDriver(),
		Bus:      defaultDriver(),
		Presence: defaultDriver(),
		Limits:   defaultLimits(),
		Log:      Log{Level: "info", Format: "json"},
		Observability: Observability{
			Address:    "127.0.0.1:9090",
			PprofAllow: []string{"127.0.0.1/32", "::1/128"},
		},
	}
}

// defaultDriver — умолчания секции порта. Имя драйвера здесь не задаётся: его
// подставляет пресет режима, и только если ключ не задан явно. Те же значения
// драйверы держат своими умолчаниями defaultOpTimeout и defaultMaxOpenConns
// (sqldb/connect.go).
func defaultDriver() Driver {
	return Driver{
		OpTimeout:    Duration(5 * time.Second),
		MaxOpenConns: 32,
	}
}

func defaultLimits() Limits {
	return Limits{
		MaxPayload:            1048576,
		MaxMessagesPerRequest: 100,
		MaxChannelsPerRequest: 100,
		MaxConnPerChannel:     100,
		MessageTTL:            Duration(24 * time.Hour),
		ChannelTTL:            Duration(24 * time.Hour),
		OnlineTTL:             Duration(120 * time.Second),
		OnlineDelta:           Duration(10 * time.Second),
	}
}

// defaultListeners подставляются, когда в файле нет ни одного [[listener]]:
// наружу — только подписка, а публикация и rest — на loopback.
// Доверенные маршруты защищены только сетевой изоляцией (NFR-21), и
// конфигурация, которую получают не думая, не должна открывать их миру;
// nginx на той же машине до loopback достаёт.
func defaultListeners() []Listener {
	return []Listener{
		{Address: "0.0.0.0:8080", Routes: []string{RouteSub}},
		{Address: "127.0.0.1:9010", Routes: []string{RoutePub, RouteRest}},
	}
}
