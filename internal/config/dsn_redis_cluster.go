package config

import (
	"crypto/tls"
	"net/url"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"
)

// Адрес Redis Cluster (ADR-0082): redis+cluster:// и rediss+cluster://.
// Форма — как у redis://: учётные данные до «@» — у каждого узла кластера,
// узлы сверх первого — параметром addr=, порт по умолчанию 6379. Узлы, не
// названные в адресе, клиент узнаёт у кластера сам (CLUSTER SLOTS).

// schemeCluster и schemeClusterTLS — схемы адреса Redis Cluster без TLS и с
// ним.
const (
	schemeCluster    = "redis+cluster"
	schemeClusterTLS = "rediss+cluster"
)

// RedisCluster отвечает, задаёт ли адрес Redis Cluster: схемы
// redis+cluster:// и rediss+cluster:// в любом регистре.
func RedisCluster(dsn string) bool {
	s := DSNScheme(dsn)
	return s == schemeCluster || s == schemeClusterTLS
}

// clusterParams — параметры адреса Cluster: те, что go-redis v9.23.0
// принимает у ParseClusterURL (setupClusterQueryParams), без параметров
// чтения с реплик (clusterReplicaParams). Номера базы (db) и skip_verify
// у адреса Cluster go-redis не знает.
var clusterParams = paramSet(nil, "addr", "client_name", "conn_max_idle_time", "conn_max_lifetime",
	"conn_max_lifetime_jitter", "dial_timeout", "dialer_retries", "dialer_retry_timeout", "failing_timeout_seconds",
	"max_active_conns", "max_concurrent_dials", "max_idle_conns", "max_redirects", "max_retries",
	"max_retry_backoff", "min_idle_conns", "min_retry_backoff", "pipeline_pool_size", "pipeline_read_buffer_size",
	"pipeline_write_buffer_size", "pool_fifo", "pool_size", "pool_timeout", "protocol", "read_timeout",
	"route_by_latency_tolerance", "write_timeout")

// clusterReplicaParams — параметры go-redis, уводящие чтение клиента Cluster
// на реплики. Драйверу годятся только мастера: реплика отстаёт, и докачка с
// неё теряла бы только что записанное.
var clusterReplicaParams = []string{"read_only", "route_by_latency", "route_randomly"}

// clusterForm — правила, свои у адреса Cluster. Путь адреса Cluster go-redis
// не читает вовсе, и /1 молча означал бы базу 0: Redis Cluster других баз не
// держит. Номер базы читается так же, как у redis:// (целым), и /00 — тоже 0.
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

// parseClusterAddress — ParseRedisAddress адреса Cluster, форму которого
// проверил redisForm. Учётные данные уходят в go-redis полями, а не строкой,
// как у Sentinel. go-redis сверяет сертификат каждого узла с именем первого
// узла адреса; без имени crypto/tls берёт его у адреса подключения — у
// узлов, которые назвал кластер, это их объявленный адрес. TLS — не ниже 1.2,
// как у одного узла и Sentinel: у Cluster go-redis версию не задаёт
// (setupClusterConn).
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
