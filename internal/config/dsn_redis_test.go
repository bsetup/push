package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sentinelSection(port, dsn string) string {
	src := oneTenant
	if port != "store" {
		src += "[store]\ndsn=\"/tmp/s.db\"\n"
	}
	return src + "[" + port + "]\ndriver=\"redis\"\ndsn=\"" + dsn + "\"\n"
}

// go-redis принимает узлы через запятую за одно имя хоста.
func TestRedisDSNWithSeveralNodesIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ port, dsn string }{
		"хранилище, два узла":      {"store", "redis://:s3cret@10.0.0.1:6379,10.0.0.2:6379/0"},
		"шина, узлы без портов":    {"bus", "redis://:s3cret@r1,r2/0"},
		"присутствие, rediss":      {"presence", "rediss://bs:s3cret@r1:6380,r2:6380/0"},
		"Sentinel через запятую":   {"bus", "redis+sentinel://:s3cret@s1:26379,s2:26379/0?master_name=m"},
		"схема с заглавной буквой": {"store", "Redis://:s3cret@r1,r2/0"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(sentinelSection(c.port, c.dsn)), noEnv)

			require.Errorf(t, err, "адрес %q с узлами через запятую обязан отвергаться", RedactDSN(c.dsn))
			assert.Containsf(t, err.Error(), c.port+".dsn", "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), "addr=", "отказ подсказывает, как перечислить узлы Sentinel: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
}

func TestSentinelDSNIsAcceptedByRedisDriver(t *testing.T) {
	const dsn = "redis+sentinel://bs:s3cret@s1:26379/0?master_name=bspush&addr=s2:26379&addr=s3:26379" +
		"&sentinel_username=watch&sentinel_password=s3cret"
	for _, port := range []string{"store", "bus", "presence"} {
		t.Run(port, func(t *testing.T) {
			_, _, err := Parse([]byte(sentinelSection(port, dsn)), noEnv)

			assert.NoErrorf(t, err, "%s.driver = \"redis\" принимает адрес Sentinel", port)
		})
	}
	_, _, err := Parse([]byte(sentinelSection("bus", "Rediss+Sentinel://s1/0?master_name=bspush")), noEnv)
	assert.NoErrorf(t, err, "схема Sentinel с TLS — в любом регистре")
}

func TestSentinelDSNFaultsAreRefused(t *testing.T) {
	for name, c := range map[string]struct{ src, key, why string }{
		"без master_name": {
			src: sentinelSection("bus", "redis+sentinel://:s3cret@s1:26379/0"), key: "bus.dsn", why: "master_name",
		},
		"пустой master_name": {
			src: sentinelSection("store", "redis+sentinel://:s3cret@s1/0?master_name="), key: "store.dsn",
			why: "master_name",
		},
		"пароль Redis параметром": {
			src: sentinelSection("presence", "redis+sentinel://s1/0?master_name=m&password=s3cret"),
			key: "presence.dsn", why: "до «@»",
		},
		"пользователь Redis параметром": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&username=bs"), key: "bus.dsn",
			why: "до «@»",
		},
		"route_randomly": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&route_randomly=true"), key: "bus.dsn",
			why: "route_randomly",
		},
		"replica_only": {
			src: sentinelSection("store", "redis+sentinel://s1/0?master_name=m&replica_only=true"),
			key: "store.dsn", why: "replica_only",
		},
		"битый процент в параметрах": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&sentinel_password=s3cret%zz"),
			key: "bus.dsn", why: "%25",
		},
		"use_disconnected_replicas": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&use_disconnected_replicas=1"),
			key: "bus.dsn", why: "use_disconnected_replicas",
		},
		"«#» в пароле Sentinel": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&sentinel_password=ab#s3cret"),
			key: "bus.dsn", why: "%23",
		},
		"«&» в пароле Sentinel": {
			src: sentinelSection("store", "redis+sentinel://s1/0?master_name=m&sentinel_password=ab&s3cret"),
			key: "store.dsn", why: "%26",
		},
		"«;» в пароле Sentinel": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&sentinel_password=ab;s3cret"),
			key: "bus.dsn", why: "%3B",
		},
		"addr без порта": {
			src: sentinelSection("bus", "redis+sentinel://:s3cret@s1/0?master_name=m&addr=s2"), key: "bus.dsn",
			why: "addr",
		},
		"Sentinel без узла": {
			src: sentinelSection("bus", "redis+sentinel://:s3cret@/0?master_name=m"), key: "bus.dsn", why: "без узла",
		},
		"порт addr не числом": {
			src: sentinelSection("bus", "redis+sentinel://:s3cret@s1/0?master_name=m&addr=s2:2637x"), key: "bus.dsn",
			why: "addr",
		},
		"повторённый master_name": {
			src: sentinelSection("store", "redis+sentinel://:s3cret@s1/0?master_name=m&master_name="),
			key: "store.dsn", why: "master_name повторён",
		},
		"хвост пароля после «&» — второй master_name": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&sentinel_password=pw&master_name=s3cret"),
			key: "bus.dsn", why: "master_name повторён",
		},
		"skip_verify без TLS": {
			src: sentinelSection("bus", "redis+sentinel://:s3cret@s1/0?master_name=m&skip_verify=true"),
			key: "bus.dsn", why: "skip_verify",
		},
		"неизвестный параметр": {
			src: sentinelSection("presence", "redis+sentinel://s1/0?master_name=m&s3cret_option=1"),
			key: "presence.dsn", why: "неизвестный параметр",
		},
		"значение не того вида": {
			src: sentinelSection("bus", "redis+sentinel://s1/0?master_name=m&dial_timeout=s3cret"), key: "bus.dsn",
			why: "значение",
		},
		"Sentinel у драйвера postgres": {
			src: oneTenant + "[store]\ndriver=\"postgres\"\ndsn=\"redis+sentinel://:s3cret@s1/0?master_name=m\"\n",
			key: "store.dsn", why: "store.driver = \"postgres\"",
		},
		"Redis у драйвера mysql": {
			src: oneTenant + "[store]\ndriver=\"mysql\"\ndsn=\"rediss://:s3cret@r1:6380/0\"\n",
			key: "store.dsn", why: "store.driver = \"mysql\"",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.Errorf(t, err, "%s: адрес обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.key, "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), c.why, "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
}

func TestRedisDSNFaultsAreRefused(t *testing.T) {
	for name, c := range map[string]struct{ port, dsn, why string }{
		"«#» в адресе":          {"store", "redis://r1/0?client_name=ab#s3cret", "%23"},
		"неизвестный параметр":  {"bus", "redis://r1/0?s3cret", "неизвестный параметр"},
		"skip_verify без TLS":   {"presence", "redis://:s3cret@r1/0?skip_verify=true", "skip_verify"},
		"срок не того вида":     {"bus", "rediss://r1/0?read_timeout=s3cret", "значение"},
		"номер базы не число":   {"store", "redis://:s3cret@r1/base", "номер базы"},
		"схема не Redis":        {"bus", "redsi://:s3cret@r1/0", "«redsi://»"},
		"адрес без схемы":       {"bus", "r1:6379", "схем"},
		"«;» в параметрах узла": {"store", "redis://r1/0?client_name=a;s3cret", "%3B"},
		"повторённый параметр":  {"bus", "redis://r1/0?client_name=a&client_name=s3cret", "client_name повторён"},
		"узел без имени":        {"bus", "redis://:s3cret@/0", "без узла"},
		"порт вне диапазона":    {"store", "redis://:s3cret@r1:99999/0", "порт"},
		"auth_empty_password":   {"store", "redis://r1/0?auth_empty_password=true", "неизвестный параметр"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(sentinelSection(c.port, c.dsn)), noEnv)

			require.Errorf(t, err, "%s: адрес обязан отвергаться проверкой, а не стартом", name)
			assert.Containsf(t, err.Error(), c.port+".dsn", "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), c.why, "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует адрес: %v", err)
		})
	}
	for _, dsn := range []string{
		"redis://r1/0?client_name=bspush&dial_timeout=3s&pool_fifo=true",
		"rediss://:pw@r1:6380/0?skip_verify=false",
		"unix:///run/redis/redis.sock?db=2",
		"rediss+sentinel://s1/0?master_name=m&skip_verify=0&addr=[::1]:26379&sentinel_password=a%23b",
		"redis+sentinel://s1/0?master_name=m&addr=s2:26379&addr=s3:26379",
	} {
		_, _, err := Parse([]byte(sentinelSection("bus", dsn)), noEnv)
		assert.NoErrorf(t, err, "адрес %q драйвер принимает — и проверка тоже", RedactDSN(dsn))
	}
}

func TestRedisDSNNumericOptions(t *testing.T) {
	for name, c := range map[string]struct{ port, dsn string }{
		"pool_size узла":     {"store", "redis://:s3cret@r1/0?pool_size=-1"},
		"pool_size Sentinel": {"bus", "redis+sentinel://:s3cret@s1/0?master_name=m&pool_size=-1"},
		"pool_size Cluster":  {"presence", "rediss+cluster://:s3cret@c1/0?pool_size=-1"},
		"отрицательный dialer_retry_timeout Sentinel": {
			"bus", "redis+sentinel://s1/0?master_name=m&sentinel_password=s3cret&dialer_retry_timeout=-1",
		},
		"отрицательный dialer_retry_timeout Cluster": {
			"presence", "redis+cluster://:s3cret@c1/0?dialer_retry_timeout=-1s",
		},
		"отрицательный номер базы в пути узла":     {"store", "redis://:s3cret@r1/-1"},
		"отрицательный db узла":                    {"store", "redis://:s3cret@r1/0?db=-1"},
		"db не исправляет отрицательный путь":      {"store", "redis://r1/-1?db=0"},
		"отрицательный номер базы в пути Sentinel": {"bus", "redis+sentinel://:s3cret@s1/-1?master_name=m"},
		"отрицательный db Sentinel":                {"bus", "redis+sentinel://:s3cret@s1/0?master_name=m&db=-1"},
		"отрицательный db Unix":                    {"store", "unix:///run/redis/redis.sock?db=-1"},
		"переполнение read_timeout Cluster": {
			"presence", "redis+cluster://:s3cret@c1/0?read_timeout=9223372037",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(sentinelSection(c.port, c.dsn)), noEnv)

			require.Errorf(t, err, "%s: числовое значение в %s.dsn обязано отвергаться", name, c.port)
			assert.Containsf(t, err.Error(), c.port+".dsn", "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), "значение параметра или номер базы", "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), c.dsn, "отказ не цитирует полный адрес")
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль")
		})
	}

	t.Run("db имеет приоритет над допустимым путём узла", func(t *testing.T) {
		addr, err := ParseRedisAddress("redis://r1/2?db=3")

		require.NoErrorf(t, err, "два допустимых номера базы не мешают разбору")
		require.NotNilf(t, addr.Node, "адрес одного узла задаёт параметры одного узла")
		assert.Equalf(t, 3, addr.Node.DB, "db из параметра заменяет номер базы из пути")
	})
}

func TestClusterDSNIsAcceptedByRedisDriver(t *testing.T) {
	for _, dsn := range []string{
		"redis+cluster://bs:s3cret@c1:6379?addr=c2:6379&addr=c3:6379&client_name=bspush",
		"Rediss+Cluster://c1/0?max_redirects=5&read_timeout=3s",
		"redis+cluster://c1/",
		"redis+cluster://c1:7000/00",
	} {
		for _, port := range []string{"store", "bus", "presence"} {
			_, _, err := Parse([]byte(sentinelSection(port, dsn)), noEnv)

			assert.NoErrorf(t, err, "%s.driver = \"redis\" принимает адрес %s", port, RedactDSN(dsn))
		}
	}
}

func TestClusterDSNFaultsAreRefused(t *testing.T) {
	for name, c := range map[string]struct{ dsn, why string }{
		"номер базы 1":            {"redis+cluster://:s3cret@c1/1", "номер базы"},
		"номер базы −1":           {"redis+cluster://:s3cret@c1/-1", "номер базы"},
		"путь не номер базы":      {"redis+cluster://:s3cret@c1/abc", "номер базы"},
		"read_only":               {"redis+cluster://:s3cret@c1?read_only=true", "read_only"},
		"route_randomly":          {"redis+cluster://c1?route_randomly=1", "route_randomly"},
		"route_by_latency":        {"redis+cluster://c1?route_by_latency=true", "route_by_latency"},
		"db параметром":           {"redis+cluster://:s3cret@c1?db=1", "неизвестный параметр"},
		"skip_verify":             {"rediss+cluster://c1?skip_verify=true", "неизвестный параметр"},
		"addr без порта":          {"redis+cluster://:s3cret@c1?addr=c2", "addr"},
		"повторённый параметр":    {"redis+cluster://c1?client_name=a&client_name=s3cret", "client_name повторён"},
		"узлы через запятую":      {"redis+cluster://:s3cret@c1,c2", "addr="},
		"master_name у Cluster":   {"redis+cluster://c1?master_name=m", "неизвестный параметр"},
		"значение не того вида":   {"redis+cluster://c1?max_redirects=s3cret", "значение"},
		"без узла":                {"redis+cluster://:s3cret@", "без узла"},
		"порт узла вне диапазона": {"redis+cluster://:s3cret@c1:99999", "порт"},
		"порт addr нулевой":       {"redis+cluster://:s3cret@c1?addr=c2:0", "addr"},
		"auth_empty_password":     {"redis+cluster://c1?auth_empty_password=true", "неизвестный параметр"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(sentinelSection("bus", c.dsn)), noEnv)

			require.Errorf(t, err, "%s: адрес обязан отвергаться проверкой, а не стартом", name)
			assert.Containsf(t, err.Error(), "bus.dsn", "отказ называет ключ: %v", err)
			assert.Containsf(t, err.Error(), c.why, "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "s3cret", "отказ не цитирует пароль: %v", err)
		})
	}
}
