package config

import (
	"net/url"
	"strings"
)

// DSNScheme нормализует регистр, чтобы SQLite не открыл DSN как путь с паролем.
func DSNScheme(dsn string) string {
	head, _, found := strings.Cut(dsn, "://")
	if !found || head == "" || !isLetter(head[0]) {
		return ""
	}
	for i := 1; i < len(head); i++ {
		c := head[i]
		if !isLetter(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return ""
		}
	}
	return strings.ToLower(head)
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// Форма ключ=значение проверяется первой: пароль libpq может содержать @tcp(...).
// MySQL-логин, начинающийся с «имя=», задают как mysql://.
func SQLDialect(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	switch DSNScheme(trimmed) {
	case "postgres", "postgresql":
		return DriverPostgres
	case "mysql":
		return DriverMySQL
	}
	if keyValueForm.MatchString(trimmed) {
		return DriverPostgres
	}
	if strings.Contains(trimmed, "@tcp(") || strings.Contains(trimmed, "@unix(") {
		return DriverMySQL
	}
	return DriverSQLite
}

// @ вне userinfo может быть частью пароля, разобранного url.Parse как путь.
func AtOutsideUserinfo(u *url.URL) bool {
	return strings.Contains(u.Path+u.RawQuery+u.Fragment, "@")
}

// pgx режет userinfo по первому @, url.Parse — по последнему.
// Хвост пароля иначе может попасть в имя хоста и журнал (NFR-22).
func PostgresUserinfoAmbiguous(dsn string) bool {
	if s := DSNScheme(dsn); s != "postgres" && s != "postgresql" {
		return false
	}
	_, rest, _ := strings.Cut(dsn, "://")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return strings.Count(rest, "@") > 1
}

// Неразобранный url.Parse адрес PostgreSQL допускается: pgx понимает несколько хостов.
func dsnBoundaryUnknown(dsn string) bool {
	switch DSNScheme(dsn) {
	case "postgres", "postgresql":
		if PostgresUserinfoAmbiguous(dsn) {
			return true
		}
		u, err := url.Parse(dsn)
		return err == nil && AtOutsideUserinfo(u)
	case "mysql", "redis", "rediss", schemeSentinel, schemeSentinelTLS, schemeCluster, schemeClusterTLS:
		u, err := url.Parse(dsn)
		return err != nil || AtOutsideUserinfo(u)
	}
	return false
}

func (c Config) checkFileDSNs(add reporter) {
	refuse := func(key, dsn, hint string) {
		if form := notAFilePath(dsn); form != "" {
			add("%s: %s открылась бы как путь к файлу SQLite — каталоги и файл на диске получили бы имена из "+
				"строки вместе с паролем; %s (NFR-22)", key, form, hint)
		}
	}
	if c.Store.Name == DriverSQLite {
		refuse("store.dsn", c.Store.DSN, "у PostgreSQL — store.driver = \"postgres\", у MySQL — store.driver = \"mysql\"")
	}
	const known = "диалект узнаётся по схемам postgres://, postgresql:// и mysql:// в любом регистре, по нотации " +
		"go-sql-driver (…@tcp(…), …@unix(…)) и по форме ключ=значение PostgreSQL; логин native MySQL DSN, " +
		"начатый «имя=», запишите как mysql://"
	if c.Presence.Name == DriverSQL && SQLDialect(c.Presence.DSN) == DriverSQLite {
		refuse("presence.dsn", c.Presence.DSN, known)
	}
	if c.Tenants.Source != TenantSourceConfig && SQLDialect(c.Tenants.DSN) == DriverSQLite {
		refuse("tenants.dsn", c.Tenants.DSN, known)
	}
}

func notAFilePath(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if s := DSNScheme(trimmed); s != "" && s != "file" {
		return "строка со схемой «" + s + "://»"
	}
	switch {
	case keyValueForm.MatchString(trimmed):
		return "строка в форме ключ=значение (libpq)"
	case strings.Contains(trimmed, "@tcp("), strings.Contains(trimmed, "@unix("):
		return "строка в нотации go-sql-driver (…@tcp(…), …@unix(…))"
	}
	if user, _, found := strings.Cut(trimmed, "@"); found && strings.Contains(user, ":") && !strings.Contains(user, "/") {
		return "строка с учётными данными «пользователь:пароль@» в начале"
	}
	return ""
}

// config проверяет DSN до запуска, чтобы юнит не застрял в перезапусках.
func (c Config) checkDSNs(add reporter) {
	refuse := func(key string) {
		add("%s: строка подключения не разобрана — граница пароля в ней не та, что увидит драйвер; символы «/ ? # @ %%» "+
			"в пароле записываются как %%2F %%3F %%23 %%40 %%25 (NFR-22)", key)
	}
	for _, p := range []struct {
		port string
		d    Driver
	}{{"store", c.Store}, {"bus", c.Bus.Driver}, {"presence", c.Presence}} {
		if driversRequiringDSN[p.port][p.d.Name] && dsnBoundaryUnknown(p.d.DSN) {
			refuse(p.port + ".dsn")
		}
	}
	if c.Tenants.Source != TenantSourceConfig && dsnBoundaryUnknown(c.Tenants.DSN) {
		refuse("tenants.dsn")
	}
}
