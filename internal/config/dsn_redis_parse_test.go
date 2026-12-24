package config

import (
	"crypto/tls"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSentinelAddressBuildsFailoverOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		dsn  string
		want goredis.FailoverOptions
	}{
		{
			name: "пароль Redis до «@», пароль Sentinel параметром",
			dsn: "redis+sentinel://:data-pw@s1:26379/2?master_name=bspush&addr=s2:26379&addr=s3:26380" +
				"&sentinel_password=watch-pw",
			want: goredis.FailoverOptions{
				MasterName: "bspush", SentinelAddrs: []string{"s1:26379", "s2:26379", "s3:26380"}, DB: 2,
				Password: "data-pw", SentinelPassword: "watch-pw",
			},
		},
		{
			name: "пользователи ACL у обоих, узел без порта",
			dsn: "redis+sentinel://bspush:data-pw@s1/0?master_name=m&sentinel_username=watch" +
				"&sentinel_password=watch-pw",
			want: goredis.FailoverOptions{
				MasterName: "m", SentinelAddrs: []string{"s1:26379"}, Username: "bspush", Password: "data-pw",
				SentinelUsername: "watch", SentinelPassword: "watch-pw",
			},
		},
		{
			name: "«+» в пароле до «@» — плюс, а не пробел",
			dsn:  "redis+sentinel://:a+b%2Fc@[::1]:26379?master_name=m",
			want: goredis.FailoverOptions{MasterName: "m", SentinelAddrs: []string{"[::1]:26379"}, Password: "a+b/c"},
		},
		{
			name: "без учётных данных, схема с заглавной",
			dsn:  "Redis+Sentinel://10.0.0.1:5000/1?master_name=m",
			want: goredis.FailoverOptions{MasterName: "m", SentinelAddrs: []string{"10.0.0.1:5000"}, DB: 1},
		},
		{
			name: "db имеет приоритет над допустимым путём",
			dsn:  "redis+sentinel://s1/2?master_name=m&db=3",
			want: goredis.FailoverOptions{MasterName: "m", SentinelAddrs: []string{"s1:26379"}, DB: 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := ParseRedisAddress(tc.dsn)
			require.NoErrorf(t, err, "адрес %q обязан разбираться", tc.dsn)
			got := addr.Failover
			require.NotNilf(t, got, "адрес %q — Sentinel", tc.dsn)

			assert.Equalf(t, tc.want.MasterName, got.MasterName, "имя мастера")
			assert.Equalf(t, tc.want.SentinelAddrs, got.SentinelAddrs, "узлы Sentinel")
			assert.Equalf(t, tc.want.DB, got.DB, "номер базы")
			assert.Equalf(t, tc.want.Username, got.Username, "пользователь Redis с данными")
			assert.Equalf(t, tc.want.Password, got.Password, "пароль Redis с данными")
			assert.Equalf(t, tc.want.SentinelUsername, got.SentinelUsername, "пользователь Sentinel")
			assert.Equalf(t, tc.want.SentinelPassword, got.SentinelPassword, "пароль Sentinel")
			assert.Nilf(t, got.TLSConfig, "redis+sentinel:// — без TLS")
		})
	}

	addr, err := ParseRedisAddress("rediss+sentinel://:pw@sentinel.internal/0?master_name=m")
	require.NoErrorf(t, err, "адрес rediss+sentinel:// обязан разбираться")
	got := addr.Failover
	require.NotNilf(t, got.TLSConfig, "rediss+sentinel:// — TLS к Sentinel и к мастеру")
	assert.Emptyf(t, got.TLSConfig.ServerName,
		"имя для сверки сертификата берётся у каждого подключения своё, а не имя первого Sentinel")
	assert.Equalf(t, uint16(tls.VersionTLS12), got.TLSConfig.MinVersion, "TLS не ниже 1.2")
	assert.Falsef(t, got.TLSConfig.InsecureSkipVerify, "сертификат проверяется")
}

func TestRedisHADialerRetryTimeout(t *testing.T) {
	for _, topology := range []struct{ name, base, sep string }{
		{"Sentinel", "redis+sentinel://s1/0?master_name=m", "&"},
		{"Cluster", "redis+cluster://c1/0", "?"},
	} {
		t.Run(topology.name, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				option      string
				wantTimeout time.Duration
				wantNoDelay bool
			}{
				{name: "параметр отсутствует"},
				{name: "пустое значение", option: "dialer_retry_timeout="},
				{name: "явный ноль", option: "dialer_retry_timeout=0", wantNoDelay: true},
				{name: "ноль миллисекунд", option: "dialer_retry_timeout=0ms", wantNoDelay: true},
				{name: "длительность", option: "dialer_retry_timeout=250ms", wantTimeout: 250 * time.Millisecond},
				{name: "число секунд", option: "dialer_retry_timeout=2", wantTimeout: 2 * time.Second},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dsn := topology.base
					if tc.option != "" {
						dsn += topology.sep + tc.option
					}
					addr, err := ParseRedisAddress(dsn)
					require.NoErrorf(t, err, "%s: адрес %q обязан разбираться", topology.name, dsn)

					var gotTimeout time.Duration
					var gotBackoff func(int) time.Duration
					if addr.Failover != nil {
						gotTimeout, gotBackoff = addr.Failover.DialerRetryTimeout, addr.Failover.DialerRetryBackoff
					} else {
						require.NotNilf(t, addr.Cluster, "адрес HA задаёт параметры Sentinel или Cluster")
						gotTimeout, gotBackoff = addr.Cluster.DialerRetryTimeout, addr.Cluster.DialerRetryBackoff
					}
					assert.Equalf(t, tc.wantTimeout, gotTimeout, "задержка повторного подключения")
					if !tc.wantNoDelay {
						assert.Nilf(t, gotBackoff, "без явного нуля отдельная функция задержки не нужна")
						return
					}
					require.NotNilf(t, gotBackoff, "явный ноль не должен подменяться задержкой по умолчанию")
					assert.Zerof(t, gotBackoff(1), "явный ноль отключает задержку первой повторной попытки")
				})
			}
		})
	}
}

func TestRedisAddressWithAtOutsideUserinfoIsRefused(t *testing.T) {
	for _, dsn := range []string{
		"redis://:12?client_name=s3cret@host",
		"redis+sentinel://:12?master_name=s3cret@host",
	} {
		_, err := ParseRedisAddress(dsn)

		require.ErrorIsf(t, err, ErrRedisUnparsed, "адрес со сдвинутой «@» не разбирается: %v", err)
		assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует адрес: %v", err)
	}
}

var paramValues = map[string]string{
	"addr": "s2:26379", "client_name": "bspush", "context_timeout_enabled": "true", "db": "0",
	"disableIdentity": "true", "failing_timeout_seconds": "1", "identitySuffix": "x", "master_name": "m",
	"max_redirects": "3", "pool_fifo": "true", "protocol": "3", "sentinel_password": "pw",
	"sentinel_username": "watch", "skip_verify": "true", "unstable_resp3": "true",
}

// go-redis проверяет тип значения каждого параметра.
func TestRedisParamListsAreAcceptedByGoRedis(t *testing.T) {
	for _, list := range []struct {
		scheme string
		params map[string]bool
	}{{"rediss", nodeParams}, {"rediss+sentinel", sentinelParams}, {"rediss+cluster", clusterParams}} {
		for param := range list.params {
			var errs []error
			for _, value := range valuesOf(param) {
				dsn := list.scheme + "://s1/0?master_name=m&" + param + "=" + value
				if param == "master_name" {
					dsn = list.scheme + "://s1/0?master_name=" + value
				}
				if list.scheme != "rediss+sentinel" {
					dsn = strings.Replace(dsn, "/0?master_name=m&", "?", 1)
				}
				_, err := ParseRedisAddress(dsn)
				if err == nil {
					errs = nil
					break
				}
				errs = append(errs, err)
			}
			assert.Emptyf(t, errs, "параметр %s адреса %s:// go-redis обязан принимать", param, list.scheme)
		}
	}
}

func valuesOf(param string) []string {
	if v, ok := paramValues[param]; ok {
		return []string{v}
	}
	return []string{"1s", "1"}
}

func TestClusterAddressBuildsClusterOptions(t *testing.T) {
	addr, err := ParseRedisAddress("rediss+cluster://bs:a+b%2Fc@c1:7000/0?addr=c2:7001&max_redirects=5")
	require.NoErrorf(t, err, "адрес Cluster обязан разбираться")
	got := addr.Cluster
	require.NotNilf(t, got, "адрес rediss+cluster:// — Cluster")
	assert.Nilf(t, addr.Node, "у адреса Cluster нет параметров одного узла")
	assert.Nilf(t, addr.Failover, "у адреса Cluster нет параметров Sentinel")

	assert.Equalf(t, []string{"c1:7000", "c2:7001"}, got.Addrs, "начальные узлы")
	assert.Equalf(t, "bs", got.Username, "пользователь")
	assert.Equalf(t, "a+b/c", got.Password, "пароль: «+» — плюс, %%2F — косая")
	assert.Equalf(t, 5, got.MaxRedirects, "параметры go-redis доходят")
	require.NotNilf(t, got.TLSConfig, "rediss+cluster:// — TLS")
	assert.Emptyf(t, got.TLSConfig.ServerName, "сертификат узла сверяется с его адресом, а не с именем первого")
	assert.Equalf(t, uint16(tls.VersionTLS12), got.TLSConfig.MinVersion, "TLS не ниже 1.2")

	plain, err := ParseRedisAddress("redis+cluster://c1")
	require.NoError(t, err)
	assert.Equalf(t, []string{"c1:6379"}, plain.Cluster.Addrs, "узел без порта — 6379")
	assert.Nilf(t, plain.Cluster.TLSConfig, "redis+cluster:// — без TLS")
}
