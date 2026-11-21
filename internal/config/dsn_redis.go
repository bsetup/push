package config

import (
	"net/url"
	"strings"
)

// Адрес драйвера redis: один узел (redis://, rediss://, unix://) или мастер за
// Sentinel (redis+sentinel://, rediss+sentinel://, ADR-0081). Правила адреса
// одни на валидатор (checkRedisDSNs) и сам драйвер: почему они здесь — в
// шапке dsn.go.

// RedisSentinel отвечает, задаёт ли адрес мастер за Sentinel: схемы
// redis+sentinel:// и rediss+sentinel:// в любом регистре.
func RedisSentinel(dsn string) bool {
	s := DSNScheme(dsn)
	return s == "redis+sentinel" || s == "rediss+sentinel"
}

// replicaParams — параметры адреса go-redis, уводящие команды клиента
// failover на реплики. Драйверу годится только мастер: история, поток шины и
// метки присутствия пишутся, а чтение с отстающей реплики потеряло бы
// записанное. route_by_latency и route_randomly go-redis ещё и не принимает
// у клиента failover паникой при сборке.
var replicaParams = []string{"replica_only", "route_by_latency", "route_randomly", "use_disconnected_replicas"}

// RedisAddressFault называет, почему драйвер redis не подключится по адресу
// так, как задумано, или отвечает пустой строкой. Строку, которую не
// разобрать как URL, правило пропускает: её отвергает правило границы пароля
// (dsnBoundaryUnknown). Текст адреса не цитирует: в нём пароль (NFR-22).
//
// Узлы через запятую — отказ у любой схемы: go-redis принимает «a,b» за одно
// имя хоста, и процесс без связи стартовал бы с записью «… недоступно при
// старте», не подключаясь никогда.
func RedisAddressFault(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return ""
	}
	if strings.Contains(u.Host, ",") {
		return "узлы через запятую — go-redis принял бы их за одно имя хоста, и связи не было бы никогда; " +
			"узлы Sentinel сверх первого перечисляются параметром addr=узел:порт адреса redis+sentinel://, " +
			"Redis Cluster не поддерживается"
	}
	if !RedisSentinel(dsn) {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	switch {
	case err != nil:
		return "параметры адреса не разобраны; символы «% & + = #» в значении параметра записываются как " +
			"%25 %26 %2B %3D %23"
	case q.Get("master_name") == "":
		return "нет параметра master_name — имени, под которым мастер известен Sentinel"
	case q.Has("username") || q.Has("password"):
		return "учётные данные Redis с данными пишутся до «@» (redis+sentinel://пользователь:пароль@узел), " +
			"а не параметрами username и password; учётные данные Sentinel — параметрами sentinel_username и " +
			"sentinel_password"
	}
	for _, p := range replicaParams {
		if q.Has(p) {
			return "параметр " + p + " не поддерживается: драйвер работает только с мастером"
		}
	}
	return ""
}

// redisSchemes — схемы адреса Redis: у драйвера СУБД такой адрес — опечатка в
// driver, и pgx или go-sql-driver отвергли бы его только при старте serve.
var redisSchemes = map[string]bool{"redis": true, "rediss": true, "redis+sentinel": true, "rediss+sentinel": true}

// checkRedisDSNs отказывает на адресе redis, по которому драйвер не
// подключится (RedisAddressFault), и на адресе Redis у драйвера СУБД
// хранилища. У драйверов sqlite и sql адрес со схемой отвергает
// checkFileDSNs, а memory и local строкой подключения не пользуются.
func (c Config) checkRedisDSNs(add reporter) {
	for _, p := range []struct {
		port string
		d    Driver
	}{{"store", c.Store}, {"bus", c.Bus.Driver}, {"presence", c.Presence}} {
		switch p.d.Name {
		case DriverRedis:
			if fault := RedisAddressFault(p.d.DSN); fault != "" {
				add("%s.dsn: %s (ADR-0081)", p.port, fault)
			}
		case DriverPostgres, DriverMySQL:
			if s := DSNScheme(p.d.DSN); redisSchemes[s] {
				add("%s.dsn: адрес со схемой «%s://» — адрес Redis, а %s.driver = %q", p.port, s, p.port, p.d.Name)
			}
		}
	}
}
