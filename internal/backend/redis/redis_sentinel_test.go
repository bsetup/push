package redis

import (
	"crypto/tls"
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
			got, err := failoverOptions(tc.dsn)
			require.NoErrorf(t, err, "адрес %q обязан разбираться", tc.dsn)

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

	got, err := failoverOptions("rediss+sentinel://:pw@sentinel.internal/0?master_name=m")
	require.NoErrorf(t, err, "адрес rediss+sentinel:// обязан разбираться")
	require.NotNilf(t, got.TLSConfig, "rediss+sentinel:// — TLS к Sentinel и к мастеру")
	assert.Emptyf(t, got.TLSConfig.ServerName,
		"имя для сверки сертификата берётся у каждого подключения своё, а не имя первого Sentinel")
	assert.Equalf(t, uint16(tls.VersionTLS12), got.TLSConfig.MinVersion, "TLS не ниже 1.2")
	assert.Falsef(t, got.TLSConfig.InsecureSkipVerify, "сертификат проверяется")
}

// Адрес Sentinel, по которому драйвер не подключится или подключится не так,
// как задумано, — отказ при сборке клиента тем же правилом, что у проверки
// конфигурации (config.RedisAddressFault), и без пароля в тексте (NFR-22).
// Узлы через запятую у redis:// — тот же отказ: go-redis принял бы их за одно
// имя хоста.
func TestSentinelAddressFaultsAreRefused(t *testing.T) {
	for name, dsn := range map[string]string{
		"без master_name":             "redis+sentinel://:s3cret@s1:26379/0",
		"пароль Redis параметром":     "redis+sentinel://s1/0?master_name=m&password=s3cret",
		"route_by_latency":            "redis+sentinel://:s3cret@s1/0?master_name=m&route_by_latency=true",
		"узлы Sentinel через запятую": "redis+sentinel://:s3cret@s1,s2/0?master_name=m",
		"битый процент в параметрах":  "redis+sentinel://s1/0?master_name=m&sentinel_password=s3cret%zz",
		"«@» вне учётных данных":      "redis+sentinel://:/s3cret@s1/0?master_name=m",
		"неизвестный параметр":        "redis+sentinel://:s3cret@s1/0?master_name=m&no_such_option=1",
		"узлы redis:// через запятую": "redis://:s3cret@r1:6379,r2:6379/0",
	} {
		t.Run(name, func(t *testing.T) {
			client, err := newClient(dsn, newPool(0, 0), nil)
			if client != nil {
				_ = client.Close()
			}

			require.Errorf(t, err, "%s: адрес обязан отвергаться при сборке клиента", name)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
}
