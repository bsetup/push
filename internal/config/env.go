package config

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// envName строит имя переменной окружения из пути ключа: BSPUSH_ плюс сегменты
// пути в верхнем регистре через подчёркивание. Элемент массива таблиц
// адресуется индексом на месте имени массива (docs/configuration.md §6).
func envName(path ...string) string {
	return envPrefix + strings.ToUpper(strings.Join(path, "_"))
}

// bxSecurityKeyEnv — алиас ключа подписи, который выставляет bitrix-env. Он
// перекрывает файл, но проигрывает общему BSPUSH_SECURITY_KEY (ADR-0014).
const bxSecurityKeyEnv = "BX_PUSH_SECURITY_KEY"

// binding связывает переменную окружения с присваиванием в конфигурацию.
type binding struct {
	name string
	set  func(string) error
}

// limitBinding — привязка ключа лимитов вместе с его именем в секции: по нему
// наследование узнаёт, какой ключ арендатор задал сам.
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

// list разбирает список-скаляр: значения через запятую. Пустая строка даёт
// пустой список — так список можно очистить через окружение.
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

// applyEnv накладывает переопределения из окружения — слой 4 приоритета.
// Ошибка разбора значения возвращается наверх: молча подставленный ноль
// означал бы, например, нулевой лимит размера тела. Лимиты арендаторов здесь
// не трогаются: их собирает наследование уже после общих (inherit.go).
func applyEnv(cfg *Config, getenv func(string) (string, bool)) error {
	// Алиас bitrix-env лежит между файлом и BSPUSH_-слоем, поэтому
	// применяется до общего списка привязок.
	if v, ok := getenv(bxSecurityKeyEnv); ok {
		cfg.Security.Key = v
	}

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
		{envName("paths", "stat"), str(&c.Paths.Stat)},

		{envName("security", "key"), str(&c.Security.Key)},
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
	bs = append(bs, driverBindings(&c.Bus, "bus")...)
	bs = append(bs, driverBindings(&c.Presence, "presence")...)
	for _, lb := range limitBindings(&c.Limits, "limits") {
		bs = append(bs, lb.binding)
	}

	// Массивы адресуются индексом; добавить элемент через окружение нельзя —
	// количество слушателей и арендаторов определяет файл (слушатели по
	// умолчанию к этому моменту уже подставлены), поэтому перебираются только
	// уже объявленные элементы.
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
		idx := strconv.Itoa(i)
		tn := &c.TenantList[i]
		bs = append(bs,
			binding{envName("tenant", idx, "id"), str(&tn.ID)},
			binding{envName("tenant", idx, "name"), str(&tn.Name)},
			binding{envName("tenant", idx, "key"), str(&tn.Key)},
			binding{envName("tenant", idx, "algo"), str(&tn.Algo)},
			binding{envName("tenant", idx, "hosts"), list(&tn.Hosts)},
			binding{envName("tenant", idx, "client_id"), str(&tn.ClientID)},
			binding{envName("tenant", idx, "enabled"), boolean(&tn.Enabled)},
		)
	}

	return bs
}

// driverBindings — ключи секции порта: у [store], [bus] и [presence] набор
// один и тот же.
func driverBindings(d *Driver, section string) []binding {
	return []binding{
		{envName(section, "driver"), str(&d.Name)},
		{envName(section, "dsn"), str(&d.DSN)},
		{envName(section, "op_timeout"), duration(&d.OpTimeout)},
		{envName(section, "max_open_conns"), integer(&d.MaxOpenConns)},
	}
}

// limitBindings переиспользуется для общих [limits] и для поарендных
// tenant[].limits — набор ключей у них один и тот же (FR-44).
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

// envPrefix — префикс переменных окружения конфигурации.
const envPrefix = "BSPUSH_"

// unknownEnv возвращает предупреждения о переменных BSPUSH_, которые не
// соответствуют ни одному ключу итоговой конфигурации: опечатка в имени или
// индекс слушателя и арендатора, которого в файле нет. Такая переменная не
// действует, и без предупреждения оператор был бы уверен в обратном (П8-07).
// Отказом это не сделано: переменные окружения юнита и контейнера общие, и
// чужая переменная с тем же префиксом не делает конфигурацию
// неработоспособной.
func unknownEnv(cfg Config, environ []string) []string {
	known := map[string]bool{}
	for _, b := range bindings(&cfg) {
		known[b.name] = true
	}
	for i := range cfg.TenantList {
		for _, lb := range limitBindings(&cfg.TenantList[i].Limits, "tenant", strconv.Itoa(i), "limits") {
			known[lb.name] = true
		}
	}

	var warnings []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, envPrefix) && !known[name] {
			warnings = append(warnings, fmt.Sprintf(
				"переменная окружения %s не соответствует ни одному ключу конфигурации и не действует: "+
					"опечатка в имени или индекс [[listener]]/[[tenant]], которого в файле нет (docs/configuration.md §6)", name))
		}
	}
	sort.Strings(warnings)
	return warnings
}
