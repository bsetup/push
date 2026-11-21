package config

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
