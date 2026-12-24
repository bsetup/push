package config

import (
	"errors"
	"net"
	"net/url"
	"strings"

	goredis "github.com/redis/go-redis/v9"
)

// RedisAddress содержит ровно одно ненулевое поле.
type RedisAddress struct {
	Node     *goredis.Options
	Failover *goredis.FailoverOptions
	Cluster  *goredis.ClusterOptions
}

// Отказ не цитирует неразобранный адрес: граница пароля неизвестна (NFR-22).
var ErrRedisUnparsed = errors.New("адрес redis не разобран как URL; символы «/ ? # @ %» в пароле " +
	"записываются как %2F %3F %23 %40 %25")

// Ошибки go-redis могут цитировать хвост пароля после неэкранированного &.
var errRedisValue = errors.New("адрес redis: значение параметра или номер базы не разобраны — номер базы " +
	"числом (/0 или db=0), сроки — «5s» или числом секунд, числа — цифрами, флаги — true, false, 1 или 0, " +
	"у unix:// — путь к сокету")

// go-redis подставил бы порт Redis вместо порта Sentinel.
const defaultSentinelPort = "26379"

// В нашем адресе Sentinel userinfo принадлежит Redis, а не Sentinel:
// ParseFailoverURL go-redis трактует эти данные наоборот (ADR-0081).
func ParseRedisAddress(dsn string) (RedisAddress, error) {
	u, err := url.Parse(dsn)
	if err != nil || AtOutsideUserinfo(u) {
		return RedisAddress{}, ErrRedisUnparsed
	}
	if fault := redisForm(dsn, u); fault != "" {
		return RedisAddress{}, errors.New("адрес redis: " + fault)
	}
	if RedisCluster(dsn) {
		return parseClusterAddress(dsn, u)
	}
	if !RedisSentinel(dsn) {
		opt, perr := goredis.ParseURL(dsn)
		if perr != nil {
			return RedisAddress{}, errRedisValue
		}
		return RedisAddress{Node: opt}, nil
	}
	// Отказ разбора параметров отверг redisForm.
	q, _ := url.ParseQuery(u.RawQuery)
	sentinelUser, sentinelPassword := q.Get("sentinel_username"), q.Get("sentinel_password")
	q.Del("sentinel_username")
	q.Del("sentinel_password")
	port := u.Port()
	if port == "" {
		port = defaultSentinelPort
	}
	plain := url.URL{
		Scheme:   strings.TrimSuffix(DSNScheme(dsn), "+sentinel"),
		Host:     net.JoinHostPort(u.Hostname(), port),
		Path:     u.Path,
		RawQuery: q.Encode(),
	}
	opt, err := goredis.ParseFailoverURL(plain.String())
	if err != nil {
		return RedisAddress{}, errRedisValue
	}
	opt.Username = u.User.Username()
	opt.Password, _ = u.User.Password()
	opt.SentinelUsername, opt.SentinelPassword = sentinelUser, sentinelPassword
	// Иначе go-redis сверяет все сертификаты с именем первого Sentinel.
	if opt.TLSConfig != nil {
		opt.TLSConfig.ServerName = ""
	}
	return RedisAddress{Failover: opt}, nil
}
