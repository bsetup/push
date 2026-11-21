package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Адрес, по которому драйвер не подключится или подключится не так, как
// задумано, — отказ при сборке клиента тем же разбором, что у проверки
// конфигурации (config.ParseRedisAddress), и без пароля в тексте (NFR-22):
// ни хвоста пароля после неэкранированных «#» и «&», ни имени неизвестного
// параметра. Узлы через запятую у redis:// — тот же отказ: go-redis принял бы
// их за одно имя хоста.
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
		"«#» в пароле Sentinel":       "redis+sentinel://s1/0?master_name=m&sentinel_password=ab#s3cret",
		"«&» в пароле Sentinel":       "redis+sentinel://s1/0?master_name=m&sentinel_password=ab&s3cret",
		"значение после «&»":          "redis://r1/0?client_name=a&dial_timeout=s3cret",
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
