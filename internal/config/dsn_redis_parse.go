package config

import (
	"errors"
	"net"
	"net/url"
	"strings"

	goredis "github.com/redis/go-redis/v9"
)

// RedisAddress — адрес драйвера redis, разобранный go-redis так, как его
// откроет драйвер: ровно одно из полей не nil — один узел, Sentinel или
// Redis Cluster.
type RedisAddress struct {
	Node     *goredis.Options
	Failover *goredis.FailoverOptions
	Cluster  *goredis.ClusterOptions
}

// ErrRedisUnparsed — отказ разбора адреса redis как URL. Текст постоянный:
// граница пароля в неразобранной строке неизвестна, и любая цитата из неё
// могла бы оказаться паролем (NFR-22).
var ErrRedisUnparsed = errors.New("адрес redis не разобран как URL; символы «/ ? # @ %» в пароле " +
	"записываются как %2F %3F %23 %40 %25")

// errRedisValue — go-redis не принял значения адреса, форму которого
// проверил redisForm. Текст постоянный: отказы go-redis цитируют значение
// параметра, а значение после неэкранированного «&» — хвост пароля.
var errRedisValue = errors.New("адрес redis: значение параметра или номер базы не разобраны — номер базы " +
	"числом (/0 или db=0), сроки — «5s» или числом секунд, числа — цифрами, флаги — true, false, 1 или 0, " +
	"у unix:// — путь к сокету")

// defaultSentinelPort — порт Sentinel по умолчанию; go-redis подставил бы
// порт Redis 6379.
const defaultSentinelPort = "26379"

// ParseRedisAddress разбирает адрес драйвера redis в параметры клиента
// go-redis (ADR-0081). Им же адрес проверяют config, reload и проверка
// апгрейда (redisAddressFault): отказ проверки и отказ старта — один. Отказ
// адреса не цитирует (NFR-22).
//
// Форма адреса Sentinel своя, а не go-redis (ParseFailoverURL): у go-redis
// учётные данные до «@» — Sentinel, а Redis с данными — параметры username и
// password. Оператор, переписавший redis://:пароль@узел в адрес Sentinel,
// отдал бы пароль Redis Sentinel'у. Здесь до «@» — Redis с данными, как у
// redis://, а Sentinel — параметры sentinel_username и sentinel_password;
// учётные данные уходят в go-redis полями, а не строкой.
func ParseRedisAddress(dsn string) (RedisAddress, error) {
	// «@» вне учётных данных — пароль, начатый «/», «?» или «#» (или цифрами
	// перед ними): url.Parse принимает такую строку, но хвост пароля вместе с
	// «@» и адресом становится путём, и go-redis цитировал бы его в отказе.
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
	// go-redis сверяет сертификат и мастера, и каждого Sentinel с именем
	// первого Sentinel из адреса. Без имени crypto/tls берёт его у адреса
	// подключения: у Sentinel — из адреса или объявленный им самим, у
	// мастера — тот, что назвал Sentinel.
	if opt.TLSConfig != nil {
		opt.TLSConfig.ServerName = ""
	}
	return RedisAddress{Failover: opt}, nil
}
