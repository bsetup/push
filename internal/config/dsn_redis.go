package config

import (
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	schemeSentinel    = "redis+sentinel"
	schemeSentinelTLS = "rediss+sentinel"
)

func RedisSentinel(dsn string) bool {
	s := DSNScheme(dsn)
	return s == schemeSentinel || s == schemeSentinelTLS
}

var redisSchemes = map[string]bool{
	"redis": true, "rediss": true, "unix": true, schemeSentinel: true, schemeSentinelTLS: true,
	schemeCluster: true, schemeClusterTLS: true,
}

const redisSchemeList = "у драйвера redis redis://, rediss://, unix://, redis+sentinel://, rediss+sentinel://, " +
	"redis+cluster:// или rediss+cluster://"

// Поддерживаемые драйвером параметры для go-redis v9.24.1:
// подмножество setupConnParams и setupFailoverConnParams.
var commonParams = []string{
	"client_name", "conn_max_idle_time", "conn_max_lifetime", "conn_max_lifetime_jitter", "db", "dial_timeout",
	"max_active_conns", "max_concurrent_dials", "max_idle_conns", "max_retries", "max_retry_backoff",
	"min_idle_conns", "min_retry_backoff", "pipeline_pool_size", "pipeline_read_buffer_size",
	"pipeline_write_buffer_size", "pool_fifo", "pool_size", "pool_timeout", "protocol", "read_timeout",
	"skip_verify", "write_timeout",
}

// Неизвестный параметр может быть хвостом пароля после неэкранированного &.
var (
	nodeParams     = paramSet(commonParams, "idle_timeout", "max_conn_age")
	sentinelParams = paramSet(commonParams, "addr", "context_timeout_enabled", "dialer_retries",
		"dialer_retry_timeout", "disableIdentity", "identitySuffix", "master_name", "route_by_latency_tolerance",
		"unstable_resp3", "sentinel_username", "sentinel_password")
)

func paramSet(common []string, own ...string) map[string]bool {
	set := map[string]bool{}
	for _, p := range append(own, common...) {
		set[p] = true
	}
	return set
}

func redisParamKnown(scheme, key string) bool {
	switch scheme {
	case schemeSentinel, schemeSentinelTLS:
		return sentinelParams[key]
	case schemeCluster, schemeClusterTLS:
		return clusterParams[key]
	}
	return nodeParams[key]
}

// Отстающая реплика может потерять только что записанную историю.
// route_by_latency и route_randomly вызывают панику failover-клиента go-redis.
var replicaParams = []string{"replica_only", "route_by_latency", "route_randomly", "use_disconnected_replicas"}

const queryHint = "символы «% & + ; = #» в значении параметра записываются как %25 %26 %2B %3B %3D %23"

func redisForm(dsn string, u *url.URL) string {
	scheme := DSNScheme(dsn)
	switch {
	case scheme == "":
		return "адрес без схемы — " + redisSchemeList
	case !redisSchemes[scheme]:
		return "схема «" + scheme + "://» — " + redisSchemeList
	case strings.Contains(dsn, "#"):
		return "«#» в адресе: хвост за ним go-redis отбросил бы; " + queryHint
	case strings.Contains(u.Host, ","):
		return "узлы через запятую — go-redis принял бы их за одно имя хоста, и связи не было бы никогда; " +
			"узлы Sentinel и Redis Cluster сверх первого перечисляются параметром addr=узел:порт адресов " +
			"redis+sentinel:// и redis+cluster://"
	case scheme != "unix" && u.Hostname() == "":
		return "адрес без узла — go-redis подставил бы localhost; узел пишется после «@» или «//»"
	case u.Port() != "" && !validPort(u.Port()):
		return "порт узла — число от 1 до 65535"
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "параметры адреса не разобраны; " + queryHint
	}
	if fault := repeatedParam(scheme, q); fault != "" {
		return fault
	}
	if fault := addrFault(q); fault != "" {
		return fault
	}
	switch {
	case RedisSentinel(dsn):
		if fault := sentinelForm(q); fault != "" {
			return fault
		}
	case RedisCluster(dsn):
		if fault := clusterForm(u, q); fault != "" {
			return fault
		}
	}
	for key := range q {
		if !redisParamKnown(scheme, key) {
			return unknownParam
		}
	}
	if q.Has("skip_verify") && scheme != "rediss" && scheme != schemeSentinelTLS {
		return "параметр skip_verify — только у rediss:// и rediss+sentinel://"
	}
	return ""
}

const unknownParam = "неизвестный параметр адреса; имя не печатается — им мог стать хвост пароля после «&»; " +
	queryHint

// url.Values.Get читает первое значение, а go-redis — последнее.
func repeatedParam(scheme string, q url.Values) string {
	for _, key := range slices.Sorted(maps.Keys(q)) {
		switch {
		case key == "addr" || len(q[key]) < 2:
		case !redisParamKnown(scheme, key):
			return unknownParam
		default:
			return "параметр " + key + " повторён — go-redis взял бы последнее значение; повтор бывает и " +
				"хвостом пароля после «&»; " + queryHint
		}
	}
	return ""
}

func sentinelForm(q url.Values) string {
	switch {
	case q.Get("master_name") == "":
		return "нет параметра master_name — имени, под которым мастер известен Sentinel"
	case q.Has("username") || q.Has("password"):
		return "учётные данные Redis с данными пишутся до «@» (redis+sentinel://пользователь:пароль@узел), " +
			"а не параметрами username и password; учётные данные Sentinel — параметрами sentinel_username и " +
			"sentinel_password"
	}
	for _, p := range replicaParams {
		if q.Has(p) {
			return "параметр " + p + " не поддерживается: драйвер работает только с мастером"
		}
	}
	return ""
}

func addrFault(q url.Values) string {
	for _, addr := range q["addr"] {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host == "" || !validPort(port) {
			return "параметр addr — узел в виде узел:порт, порт обязателен и числом от 1 до 65535"
		}
	}
	return ""
}

func validPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0
}

// Пустой DSN и неизвестную границу пароля отвергают отдельные правила.
func redisAddressFault(dsn string) string {
	if dsn == "" || dsnBoundaryUnknown(dsn) {
		return ""
	}
	if _, err := ParseRedisAddress(dsn); err != nil {
		return err.Error()
	}
	return ""
}

var sqlStoreDrivers = map[string]bool{DriverPostgres: true, DriverMySQL: true}

func (c Config) checkRedisDSNs(add reporter) {
	for _, p := range []struct {
		port string
		d    Driver
	}{{"store", c.Store}, {"bus", c.Bus.Driver}, {"presence", c.Presence}} {
		switch {
		case p.d.Name == DriverRedis:
			if fault := redisAddressFault(p.d.DSN); fault != "" {
				add("%s.dsn: %s (ADR-0081)", p.port, fault)
			}
		case sqlStoreDrivers[p.d.Name]:
			if s := DSNScheme(p.d.DSN); redisSchemes[s] && s != "unix" {
				add("%s.dsn: адрес со схемой «%s://» — адрес Redis, а %s.driver = %q", p.port, s, p.port, p.d.Name)
			}
		}
	}
}
