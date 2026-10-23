package config

import (
	"net/url"
	"strings"
)

// Границы пароля в строке подключения: правила, по которым драйверы redis и
// sqldb отвергают строку постоянным текстом до своих разборщиков, RedactDSN
// скрывает её целиком, а валидатор отказывает ещё в config (Ф-М14). Правила
// живут здесь, потому что config драйверов не импортирует
// (docs/development.md §4), а драйверы config — могут.

// AtOutsideUserinfo отвечает, оказался ли «@» разобранного URL вне учётных
// данных — в пути, query или фрагменте. Так url.Parse читает пароль, начатый
// «/», «?» или «#» (или цифрами перед ними): начало пароля — порт, остальное
// вместе с «@» и адресом — путь (redis://:/секрет@host/0). Граница пароля в
// такой строке не там, где её видит разбор, и любой текст о ней — в том числе
// отказ разборщика драйвера — цитировал бы пароль.
//
// Правило одно на четыре места: RedactDSN скрывает такую строку целиком, а
// драйверы redis и sqldb (mysql://, postgres://) отвергают её постоянным
// текстом до своих разборщиков. Живёт здесь, потому что config драйверов не
// импортирует (docs/development.md §4), а драйверы config — могут.
func AtOutsideUserinfo(u *url.URL) bool {
	return strings.Contains(u.Path+u.RawQuery+u.Fragment, "@")
}

// PostgresUserinfoAmbiguous отвечает, видят ли pgx и url.Parse учётные данные
// URL PostgreSQL по-разному. pgx, как libpq, режет их по первому «@» до
// первого «/» (pgconn/parse_url.go), url.Parse — по последнему: в пароле с
// сырым «@» (и с «%40» перед вторым «@») хвост пароля у pgx становится именем
// хоста, и отказ подключения печатает его в journald (финальная проверка,
// Ф-В4). Два «@» в этом отрезке значат одно — граница пароля неизвестна:
// RedactDSN скрывает такую строку целиком, драйвер sqldb отвергает её
// постоянным текстом. У mysql:// и redis:// разборщики режут по последнему
// «@», как url.Parse, и правило им не нужно.
func PostgresUserinfoAmbiguous(dsn string) bool {
	rest, ok := strings.CutPrefix(dsn, "postgresql://")
	if !ok {
		rest, ok = strings.CutPrefix(dsn, "postgres://")
	}
	if !ok {
		return false
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return strings.Count(rest, "@") > 1
}

// dsnBoundaryUnknown отвечает, отвергнет ли драйвер строку подключения до
// своего разборщика, потому что граница пароля в ней не та, что видит разбор:
// у mysql:// и redis:// — строка, которой не принимает url.Parse (её отказ
// цитирует фрагмент пароля), и «@» вне учётных данных; у postgres:// и
// postgresql:// — «@» вне учётных данных и два «@» до первого «/». Строку
// PostgreSQL, которой не принимает url.Parse, драйвер отдаёт pgx (многоадресный
// URL законен), и здесь она не отвергается. Остальные формы — ключ=значение,
// нотация go-sql-driver, путь к файлу — правилам не подлежат.
func dsnBoundaryUnknown(dsn string) bool {
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		if PostgresUserinfoAmbiguous(dsn) {
			return true
		}
		u, err := url.Parse(dsn)
		return err == nil && AtOutsideUserinfo(u)
	case strings.HasPrefix(dsn, "mysql://"), strings.HasPrefix(dsn, "redis://"), strings.HasPrefix(dsn, "rediss://"):
		u, err := url.Parse(dsn)
		return err != nil || AtOutsideUserinfo(u)
	}
	return false
}

// checkDSNs отказывает на строке подключения, которую драйвер отвергнет при
// старте serve: config зовётся из ExecStartPre, и зелёная проверка при
// неразбираемой строке значила бы юнит в перезапусках до StartLimitBurst.
// Строка в отказ не попадает ни целиком, ни фрагментом — граница пароля в ней
// неизвестна (NFR-22). Проверяются только строки, которыми драйвер
// пользуется.
func (c Config) checkDSNs(add reporter) {
	refuse := func(key string) {
		add("%s: строка подключения не разобрана — граница пароля в ней не та, что увидит драйвер; символы «/ ? # @ %%» "+
			"в пароле записываются как %%2F %%3F %%23 %%40 %%25 (NFR-22)", key)
	}
	for _, p := range []struct {
		port string
		d    Driver
	}{{"store", c.Store}, {"bus", c.Bus}, {"presence", c.Presence}} {
		if driversRequiringDSN[p.port][p.d.Name] && dsnBoundaryUnknown(p.d.DSN) {
			refuse(p.port + ".dsn")
		}
	}
	if c.Tenants.Source != TenantSourceConfig && dsnBoundaryUnknown(c.Tenants.DSN) {
		refuse("tenants.dsn")
	}
}
