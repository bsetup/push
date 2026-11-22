package config

import (
	"crypto/tls"
	"strings"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Адрес Sentinel (ADR-0081) переводится в параметры клиента failover go-redis
// так, как его читает оператор, а не как go-redis: учётные данные до «@» —
// Redis с данными, как у redis://, а не Sentinel; учётные данные Sentinel —
// параметрами sentinel_username и sentinel_password; узел без порта — порт
// Sentinel 26379, а не 6379; узлы сверх первого — параметром addr=. TLS
// rediss+sentinel:// сверяет сертификат с именем того узла, к которому
// подключается: Sentinel — с его именем из адреса, мастера — с адресом,
// который назвал Sentinel, а не с именем первого Sentinel.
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

// «@» вне учётных данных — пароль, начатый «?» (или цифрами перед ним), —
// отказ постоянным текстом и у самого разбора, а не только у проверки:
// url.Parse принимает redis://:12?client_name=x@host за узел без имени с
// портом 12, и драйвер подключался бы не туда, цитируя хвост пароля.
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

// paramValues — годное значение каждого параметра списков nodeParams,
// sentinelParams и clusterParams: go-redis проверяет вид значения.
var paramValues = map[string]string{
	"addr": "s2:26379", "client_name": "bspush", "context_timeout_enabled": "true", "db": "0",
	"disableIdentity": "true", "failing_timeout_seconds": "1", "identitySuffix": "x", "master_name": "m",
	"max_redirects": "3", "pool_fifo": "true", "protocol": "3", "sentinel_password": "pw",
	"sentinel_username": "watch", "skip_verify": "true", "unstable_resp3": "true",
}

// Каждый параметр белого списка go-redis v9.23.0 принимает у своего вида
// адреса — одного узла, Sentinel и Cluster: список повторяет go-redis
// (ADR-0081), и обновление библиотеки, снявшее параметр, даёт отказ здесь, а
// не отказ старта у оператора.
// Параметры без своего значения в paramValues — сроки и числа: «1s» go-redis
// принимает у срока, «1» — у числа, и вид параметра здесь пробуется по очереди.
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

// valuesOf — значения, которые пробуются у параметра.
func valuesOf(param string) []string {
	if v, ok := paramValues[param]; ok {
		return []string{v}
	}
	return []string{"1s", "1"}
}

// Адрес Redis Cluster (ADR-0082) переводится в параметры клиента Cluster
// go-redis: узел адреса и узлы addr= — начальные узлы, учётные данные до «@»
// — у каждого узла, TLS сверяет сертификат каждого узла с его собственным
// адресом, а не с именем первого: остальные узлы кластер называет сам.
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
