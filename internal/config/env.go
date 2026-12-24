package config

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

func envName(path ...string) string {
	return EnvPrefix + strings.ToUpper(strings.Join(path, "_"))
}

type binding struct {
	name string
	set  func(string) error
}

type limitBinding struct {
	binding
	key string
}

func str(dst *string) func(string) error {
	return func(v string) error { *dst = v; return nil }
}

func integer(dst *int) func(string) error {
	return func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("ожидалось целое число, получено %q", v)
		}
		*dst = n
		return nil
	}
}

func boolean(dst *bool) func(string) error {
	return func(v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("ожидалось булево значение, получено %q", v)
		}
		*dst = b
		return nil
	}
}

func duration(dst *Duration) func(string) error {
	return func(v string) error { return dst.UnmarshalText([]byte(v)) }
}

func list(dst *[]string) func(string) error {
	return func(v string) error {
		if v == "" {
			*dst = nil
			return nil
		}
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			out = append(out, strings.TrimSpace(p))
		}
		*dst = out
		return nil
	}
}

func applyEnv(cfg *Config, getenv func(string) (string, bool)) error {
	for _, b := range bindings(cfg) {
		v, ok := getenv(b.name)
		if !ok {
			continue
		}
		if err := b.set(v); err != nil {
			return fmt.Errorf("%s: %w", b.name, err)
		}
	}
	return nil
}

func bindings(c *Config) []binding {
	bs := []binding{
		{envName("server", "mode"), str(&c.Server.Mode)},
		{envName("server", "cloud_mode"), boolean(&c.Server.CloudMode)},
		{envName("server", "instance_suffix"), str(&c.Server.InstanceSuffix)},
		{envName("server", "read_header_timeout"), duration(&c.Server.ReadHeaderTimeout)},
		{envName("server", "read_body_timeout"), duration(&c.Server.ReadBodyTimeout)},
		{envName("server", "idle_timeout"), duration(&c.Server.IdleTimeout)},
		{envName("server", "max_header_bytes"), integer(&c.Server.MaxHeaderBytes)},
		{envName("server", "max_buffer_bytes"), integer(&c.Server.MaxBufferBytes)},
		{envName("server", "shutdown_delay"), duration(&c.Server.ShutdownDelay)},
		{envName("server", "shutdown_timeout"), duration(&c.Server.ShutdownTimeout)},

		{envName("paths", "sub"), str(&c.Paths.Sub)},
		{envName("paths", "subws"), str(&c.Paths.SubWS)},
		{envName("paths", "pub"), str(&c.Paths.Pub)},
		{envName("paths", "rest"), str(&c.Paths.Rest)},

		{envName("security", "algo"), str(&c.Security.Algo)},
		{envName("security", "trusted_proxies"), list(&c.Security.TrustedProxies)},
		{envName("security", "test_key"), str(&c.Security.TestKey)},

		{envName("tenants", "source"), str(&c.Tenants.Source)},
		{envName("tenants", "dsn"), str(&c.Tenants.DSN)},
		{envName("tenants", "reload_interval"), duration(&c.Tenants.ReloadInterval)},

		{envName("log", "level"), str(&c.Log.Level)},
		{envName("log", "format"), str(&c.Log.Format)},
		{envName("log", "file"), str(&c.Log.File)},

		{envName("observability", "address"), str(&c.Observability.Address)},
		{envName("observability", "pprof_enabled"), boolean(&c.Observability.PprofEnabled)},
		{envName("observability", "pprof_allow"), list(&c.Observability.PprofAllow)},
	}

	bs = append(bs, driverBindings(&c.Store, "store")...)
	bs = append(bs, driverBindings(&c.Bus.Driver, "bus")...)
	bs = append(bs, binding{envName("bus", "retention"), duration(&c.Bus.Retention)})
	bs = append(bs, driverBindings(&c.Presence, "presence")...)
	for _, lb := range limitBindings(&c.Limits, "limits") {
		bs = append(bs, lb.binding)
	}

	for i := range c.Listeners {
		idx := strconv.Itoa(i)
		l := &c.Listeners[i]
		bs = append(bs,
			binding{envName("listener", idx, "address"), str(&l.Address)},
			binding{envName("listener", idx, "routes"), list(&l.Routes)},
			binding{envName("listener", idx, "tls", "cert_file"), str(&l.TLS.CertFile)},
			binding{envName("listener", idx, "tls", "key_file"), str(&l.TLS.KeyFile)},
		)
	}

	for i := range c.TenantList {
		bs = append(bs, tenantBindings(&c.TenantList[i])...)
	}

	return bs
}

func driverBindings(d *Driver, section string) []binding {
	return []binding{
		{envName(section, "driver"), str(&d.Name)},
		{envName(section, "dsn"), str(&d.DSN)},
		{envName(section, "op_timeout"), duration(&d.OpTimeout)},
		{envName(section, "max_open_conns"), integer(&d.MaxOpenConns)},
	}
}

func limitBindings(l *Limits, prefix ...string) []limitBinding {
	at := func(key string, set func(string) error) limitBinding {
		return limitBinding{binding{envName(append(append([]string{}, prefix...), key)...), set}, key}
	}
	return []limitBinding{
		at("max_payload", integer(&l.MaxPayload)),
		at("max_messages_per_request", integer(&l.MaxMessagesPerRequest)),
		at("max_channels_per_request", integer(&l.MaxChannelsPerRequest)),
		at("max_conn_per_channel", integer(&l.MaxConnPerChannel)),
		at("max_connections", integer(&l.MaxConnections)),
		at("max_connections_per_addr", integer(&l.MaxConnectionsPerAddr)),
		at("message_ttl", duration(&l.MessageTTL)),
		at("channel_ttl", duration(&l.ChannelTTL)),
		at("online_ttl", duration(&l.OnlineTTL)),
		at("online_delta", duration(&l.OnlineDelta)),
		at("rate_limit_enabled", boolean(&l.RateLimitEnabled)),
		at("rate_limit_pub_rps", integer(&l.RateLimitPubRPS)),
		at("rate_limit_pub_burst", integer(&l.RateLimitPubBurst)),
		at("rate_limit_sub_rps", integer(&l.RateLimitSubRPS)),
		at("rate_limit_sub_burst", integer(&l.RateLimitSubBurst)),
	}
}

const EnvPrefix = "BSPUSH_"

// Чужая переменная с общим префиксом не делает конфигурацию неработоспособной.
func unknownEnv(cfg Config, environ []string) []string {
	known := map[string]bool{}
	for _, b := range bindings(&cfg) {
		known[b.name] = true
	}
	// ID нельзя переопределять: подсказка о несуществующем ID здесь неверна.
	idVars := map[string]bool{}
	for i := range cfg.TenantList {
		t := &cfg.TenantList[i]
		for _, lb := range tenantLimitBindings(t) {
			known[lb.name] = true
		}
		if envAddressable(t.ID) {
			idVars[tenantEnvName(t.ID, "id")] = true
		}
	}

	var warnings []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, EnvPrefix) && !known[name] {
			why := "опечатка в имени, индекс [[listener]] или id [[tenant]], которых в конфигурации нет (site/content/docs/configuration/params.md, раздел «Переменные окружения»)"
			if idVars[name] {
				why = "id арендатора окружением не переопределяется — по нему переменные и находят арендатора (ADR-0066)"
			}
			warnings = append(warnings, fmt.Sprintf(
				"переменная окружения %s не соответствует ни одному ключу конфигурации и не действует: %s", name, why))
		}
	}
	sort.Strings(warnings)
	return warnings
}
