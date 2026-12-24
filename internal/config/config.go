package config

import (
	"fmt"
	"time"
)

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
	Include       []string      `toml:"include"`
	Server        Server        `toml:"server"`
	Listeners     []Listener    `toml:"listener"`
	Paths         Paths         `toml:"paths"`
	Security      Security      `toml:"security"`
	Tenants       Tenants       `toml:"tenants"`
	TenantList    []Tenant      `toml:"tenant"`
	Store         Driver        `toml:"store"`
	Bus           Bus           `toml:"bus"`
	Presence      Driver        `toml:"presence"`
	Limits        Limits        `toml:"limits"`
	Log           Log           `toml:"log"`
	Observability Observability `toml:"observability"`

	files []string
}

type Server struct {
	Mode string `toml:"mode"`

	CloudMode         bool     `toml:"cloud_mode"`
	InstanceSuffix    string   `toml:"instance_suffix"`
	ReadHeaderTimeout Duration `toml:"read_header_timeout"`

	ReadBodyTimeout Duration `toml:"read_body_timeout"`
	IdleTimeout     Duration `toml:"idle_timeout"`
	// MaxHeaderBytes ограничивает разбор query и подпротоколов до проверки подписи.
	MaxHeaderBytes int `toml:"max_header_bytes"`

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

type Security struct {
	Algo           string   `toml:"algo"`
	TrustedProxies []string `toml:"trusted_proxies"`
	TestKey        string   `toml:"test_key"`
}

type Tenants struct {
	Include        []string `toml:"include"`
	Source         string   `toml:"source"`
	DSN            string   `toml:"dsn"`
	ReloadInterval Duration `toml:"reload_interval"`
}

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

	// ownLimits отличает заданные арендатором лимиты при повторном наследовании.
	ownLimits map[string]bool

	origin origin
}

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
		Bus:      defaultBus(),
		Presence: defaultDriver(),
		Limits:   defaultLimits(),
		Log:      Log{Level: "info", Format: "json"},
		Observability: Observability{
			Address:    "127.0.0.1:9090",
			PprofAllow: []string{"127.0.0.1/32", "::1/128"},
		},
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

func defaultListeners() []Listener {
	return []Listener{
		{Address: "0.0.0.0:8080", Routes: []string{RouteSub}},
		{Address: "127.0.0.1:9010", Routes: []string{RoutePub, RouteRest}},
	}
}
