package redis

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/config"
)

// Адрес Sentinel (ADR-0081): redis+sentinel:// и rediss+sentinel://. Мастера
// драйвер узнаёт у Sentinel при каждом новом соединении, а клиент failover
// go-redis сам уходит со старого мастера, когда Sentinel объявляет новый.
//
// Форма адреса своя, а не go-redis (ParseFailoverURL): у go-redis учётные
// данные до «@» — Sentinel, а Redis с данными — параметры username и
// password. Оператор, переписавший redis://:пароль@узел в адрес Sentinel,
// отдал бы пароль Redis Sentinel'у, и связи не было бы ни с тем, ни с
// другим. Здесь до «@» — Redis с данными, как у redis://, а Sentinel —
// параметры sentinel_username и sentinel_password.

// defaultSentinelPort — порт Sentinel по умолчанию; go-redis подставил бы
// порт Redis 6379.
const defaultSentinelPort = "26379"

// failoverOptions разбирает адрес Sentinel в параметры клиента failover
// go-redis. Отказ — правилом config.RedisAddressFault, общим с проверкой
// конфигурации, и без пароля в тексте (NFR-22): учётные данные в go-redis
// уходят полями, а не строкой, и его отказ разбора их не цитирует.
func failoverOptions(dsn string) (*goredis.FailoverOptions, error) {
	u, err := url.Parse(dsn)
	if err != nil || config.AtOutsideUserinfo(u) {
		return nil, errUnparsedDSN
	}
	if fault := config.RedisAddressFault(dsn); fault != "" {
		return nil, errors.New("адрес redis: " + fault)
	}
	// Отказ разбора параметров отвергло правило выше.
	q, _ := url.ParseQuery(u.RawQuery)
	sentinelUser, sentinelPassword := q.Get("sentinel_username"), q.Get("sentinel_password")
	q.Del("sentinel_username")
	q.Del("sentinel_password")
	port := u.Port()
	if port == "" {
		port = defaultSentinelPort
	}
	plain := url.URL{
		Scheme:   strings.TrimSuffix(config.DSNScheme(dsn), "+sentinel"),
		Host:     net.JoinHostPort(u.Hostname(), port),
		Path:     u.Path,
		RawQuery: q.Encode(),
	}
	opt, err := goredis.ParseFailoverURL(plain.String())
	if err != nil {
		return nil, fmt.Errorf("адрес redis не разобран: %w", err)
	}
	opt.Username = u.User.Username()
	opt.Password, _ = u.User.Password()
	opt.SentinelUsername, opt.SentinelPassword = sentinelUser, sentinelPassword
	// go-redis сверяет сертификат и мастера, и каждого Sentinel с именем
	// первого Sentinel из адреса. Без имени crypto/tls берёт его у адреса
	// подключения: у Sentinel — из адреса, у мастера — тот, что назвал
	// Sentinel.
	if opt.TLSConfig != nil {
		opt.TLSConfig.ServerName = ""
	}
	return opt, nil
}
