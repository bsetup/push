package config

import (
	"crypto/tls"
	"net/url"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"
)

const (
	schemeCluster    = "redis+cluster"
	schemeClusterTLS = "rediss+cluster"
)

func RedisCluster(dsn string) bool {
	s := DSNScheme(dsn)
	return s == schemeCluster || s == schemeClusterTLS
}

// Поддерживаемые драйвером параметры Cluster для go-redis v9.24.1:
// подмножество setupClusterQueryParams. Драйвер не принимает db и skip_verify.
var clusterParams = paramSet(nil, "addr", "client_name", "conn_max_idle_time", "conn_max_lifetime",
	"conn_max_lifetime_jitter", "dial_timeout", "dialer_retries", "dialer_retry_timeout", "failing_timeout_seconds",
	"max_active_conns", "max_concurrent_dials", "max_idle_conns", "max_redirects", "max_retries",
	"max_retry_backoff", "min_idle_conns", "min_retry_backoff", "pipeline_pool_size", "pipeline_read_buffer_size",
	"pipeline_write_buffer_size", "pool_fifo", "pool_size", "pool_timeout", "protocol", "read_timeout",
	"route_by_latency_tolerance", "write_timeout")

var clusterReplicaParams = []string{"read_only", "route_by_latency", "route_randomly"}

func clusterForm(u *url.URL, q url.Values) string {
	if path := strings.TrimPrefix(u.Path, "/"); path != "" {
		if db, err := strconv.Atoi(path); err != nil || db != 0 {
			return "номер базы у Redis Cluster — только 0: других баз кластер не держит"
		}
	}
	for _, p := range clusterReplicaParams {
		if q.Has(p) {
			return "параметр " + p + " не поддерживается: драйвер работает только с мастерами"
		}
	}
	return ""
}

// go-redis сверяет все сертификаты с именем первого узла; пустое ServerName
// позволяет crypto/tls сверять имя каждого узла.
func parseClusterAddress(dsn string, u *url.URL) (RedisAddress, error) {
	plain := url.URL{
		Scheme:   strings.TrimSuffix(DSNScheme(dsn), "+cluster"),
		Host:     u.Host,
		RawQuery: u.RawQuery,
	}
	opt, err := goredis.ParseClusterURL(plain.String())
	if err != nil {
		return RedisAddress{}, errRedisValue
	}
	opt.Username = u.User.Username()
	opt.Password, _ = u.User.Password()
	if opt.TLSConfig != nil {
		opt.TLSConfig.ServerName = ""
		opt.TLSConfig.MinVersion = tls.VersionTLS12
	}
	return RedisAddress{Cluster: opt}, nil
}
