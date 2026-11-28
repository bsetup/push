package config

import (
	"net/url"
	"strings"
)

// Границы пароля в строке подключения: правила, по которым драйверы redis и
// sqldb отвергают строку постоянным текстом до своих разборщиков, RedactDSN
// скрывает её целиком, а валидатор отказывает ещё в config. Правила живут
// здесь: ими пользуется сам config, а драйверы импортируют config, и обратный
// импорт замкнул бы цикл.

// DSNScheme — схема строки подключения, записанной адресом URL: всё до «://»
// в нижнем регистре, если это схема по грамматике RFC 3986 §3.1 (буква, затем
// буквы, цифры, «+», «-», «.»), иначе — пустая строка. Схема регистра не
// различает: Postgres:// — тот же адрес, что postgres://. С учётом регистра
// SQLDialect отдал бы такую строку драйверу SQLite как путь к файлу, и пароль
// стал бы именем каталога. У ключа=значения libpq и нотации go-sql-driver
// схемы нет, и «://» в значении ключа (sslrootcert=file://…) схемой не
// считается.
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

// SQLDialect — СУБД по строке подключения там, где драйвер в конфигурации
// назван один на все диалекты (presence.driver = "sql", tenants.dsn):
// postgres:// и postgresql:// — PostgreSQL, mysql:// и нотация go-sql-driver
// (…@tcp(…), …@unix(…)) — MySQL, форма ключ=значение libpq — PostgreSQL,
// иначе — путь к файлу SQLite. Схема — без учёта регистра. Ключ=значение
// проверяется раньше «@tcp(…)»/«@unix(…)»: в пароле libpq эти подстроки
// встречаются, а в имени файла SQLite формы «ключ=» нет — файл с таким именем
// записывается как «./dbname=archive» или URI. Логин native MySQL DSN,
// начатый «имя=», поэтому неотличим от формы libpq — для presence и tenants
// его записывают как mysql://, где схема имеет приоритет. Правило одно на
// драйвер sqldb (sqldb.Dialect) и валидатор (fileDSN, checkFileDSNs): своя
// копия в валидаторе расходилась бы с драйвером.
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

// AtOutsideUserinfo отвечает, оказался ли «@» разобранного URL вне учётных
// данных: в пути, query или фрагменте. Так url.Parse читает пароль, начатый
// «/», «?» или «#» (или цифрами перед ними): начало пароля — порт, остальное
// вместе с «@» и адресом — путь (redis://:/секрет@host/0). Граница пароля в
// такой строке не там, где её видит разбор, и любой текст о ней, в том числе
// отказ разборщика драйвера, цитировал бы пароль.
//
// Правило одно на четыре места: RedactDSN, валидатор (dsnBoundaryUnknown) и
// драйверы redis и sqldb (mysql://, postgres://); почему оно здесь — в шапке
// файла.
func AtOutsideUserinfo(u *url.URL) bool {
	return strings.Contains(u.Path+u.RawQuery+u.Fragment, "@")
}

// PostgresUserinfoAmbiguous отвечает, видят ли pgx и url.Parse учётные данные
// URL PostgreSQL по-разному. pgx, как libpq, режет их по первому «@» до
// первого «/» (pgconn/parse_url.go), url.Parse — по последнему: в пароле с
// сырым «@» (и с «%40» перед вторым «@») хвост пароля у pgx становится именем
// хоста, и отказ подключения печатает его в journald. Два «@» в этом отрезке
// значат, что граница пароля неизвестна: RedactDSN скрывает такую строку
// целиком, драйвер sqldb отвергает её постоянным текстом. У mysql:// и
// redis:// разборщики режут по последнему «@», как url.Parse, и правило им не
// нужно. Схема — в любом регистре: драйвер приводит её к строчной и отдаёт
// строку pgx.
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

// dsnBoundaryUnknown отвечает, отвергнет ли драйвер строку подключения до
// своего разборщика, потому что граница пароля в ней не та, что видит разбор:
// у mysql://, redis:// и адресов Sentinel и Cluster (redis+sentinel://,
// redis+cluster://) — строка,
// которой не принимает url.Parse (её отказ цитирует фрагмент пароля), и «@»
// вне учётных данных; у postgres:// и postgresql:// — «@» вне учётных данных
// и два «@» до первого «/». Строку PostgreSQL, которой не принимает
// url.Parse, драйвер отдаёт pgx (многоадресный URL законен), и здесь она не
// отвергается. Остальные формы — ключ=значение,
// нотация go-sql-driver, путь к файлу — правилам не подлежат. Схема — в любом
// регистре (DSNScheme).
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

// checkFileDSNs отказывает на строке подключения к СУБД там, где её открыл бы
// драйвер SQLite как путь к файлу: store.driver = "sqlite", а у
// presence.driver = "sql" и tenants.dsn — строка, в которой диалект не
// узнан. Опечатка в схеме, неподдерживаемая СУБД, забытый store.driver или
// форма, которой правило диалекта не знает, иначе молча открывали бы файл, и
// строка вместе с паролем становилась бы каталогами и файлом на диске.
// Отказ называет ключ и форму строки, но не саму строку.
//
// Форма ключ=значение libpq — адрес PostgreSQL у всех трёх потребителей
// (SQLDialect), и отказом она остаётся только там, где драйвер назван SQLite
// явно: store.driver = "sqlite" открыл бы её как путь к файлу.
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

// notAFilePath называет форму строки подключения к СУБД, если строка —
// не путь к файлу SQLite, и пусто, если путь. Формы: адрес со схемой, кроме
// file: (URI самого SQLite); ключ=значение libpq (то же правило, что у
// RedactDSN); нотация go-sql-driver; учётные данные «пользователь:пароль@» в
// начале строки (go-sql-driver без адреса: user:pass@/db). Схема в отказе
// печатается: до «://» пароля нет. Путь с «@» в имени каталога законен: до
// первого «@» в нём стоит «/».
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
	}{{"store", c.Store}, {"bus", c.Bus.Driver}, {"presence", c.Presence}} {
		if driversRequiringDSN[p.port][p.d.Name] && dsnBoundaryUnknown(p.d.DSN) {
			refuse(p.port + ".dsn")
		}
	}
	if c.Tenants.Source != TenantSourceConfig && dsnBoundaryUnknown(c.Tenants.DSN) {
		refuse("tenants.dsn")
	}
}
