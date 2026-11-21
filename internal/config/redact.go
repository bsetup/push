package config

import (
	"net/url"
	"regexp"
	"strings"
)

// Redacted — то, чем подменяется секрет во всех текстовых представлениях
// конфигурации (NFR-22). Своя константа, а не заимствованная у tenant.Secret:
// tenant импортирует config, и обратный импорт замкнул бы цикл.
const Redacted = "[скрыто]"

// RedactDSN скрывает пароль в строке подключения, оставляя читаемым адрес:
// эксплуатанту нужно знать, к какому серверу подключится процесс, и печатать
// строку целиком ради этого нельзя (NFR-22).
//
// Форм у строки три, и у каждой своё правило, где кончается пароль: URL
// (redis, postgres, mysql://), ключ=значение PostgreSQL (libpq) и нотация
// go-sql-driver (user:pass@tcp(host:port)/db). Разбор здесь свой, без
// драйверов: драйвер понимает только свою форму, а импорт пакетов redis и
// sqldb замкнул бы цикл (см. шапку dsn.go). Строка, которую не удалось
// разобрать ни одним правилом, скрывается целиком: где в ней пароль, сказать
// нельзя, а угадывать значит однажды угадать неверно.
func RedactDSN(dsn string) string {
	switch {
	case dsn == "":
		return ""
	case keyValueForm.MatchString(dsn):
		// Проверка идёт раньше URL: значение ключа само может содержать "://"
		// (sslrootcert=file://…), а URL с ключа=значения не начинается никогда.
		return redactKeyValue(dsn)
	case strings.Contains(dsn, "://"):
		return redactURL(dsn)
	default:
		return redactMySQL(dsn)
	}
}

// keyValueForm узнаёт форму libpq: первым идёт ключ, за ним «=».
var keyValueForm = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*\s*=`)

// redactKeyValue разбирает форму libpq: пары «ключ=значение» через пробелы,
// пробелы вокруг «=» допустимы, значение — либо слово до пробела, либо строка
// в одинарных кавычках с экранированием обратной косой чертой. Значение
// ключа-пароля подменяется, остальное переносится как было. Нарушенная
// грамматика — незакрытая кавычка, ключ без «=» — скрывает строку целиком:
// граница пароля в такой строке неизвестна.
func redactKeyValue(dsn string) string {
	var b strings.Builder
	i := 0
	for {
		j := skipSpaces(dsn, i)
		b.WriteString(dsn[i:j])
		if j == len(dsn) {
			return b.String()
		}

		keyEnd := j
		for keyEnd < len(dsn) && dsn[keyEnd] != '=' && !isSpace(dsn[keyEnd]) {
			keyEnd++
		}
		eq := skipSpaces(dsn, keyEnd)
		if eq == len(dsn) || dsn[eq] != '=' {
			return Redacted
		}
		start := skipSpaces(dsn, eq+1)
		end, ok := valueEnd(dsn, start)
		if !ok {
			return Redacted
		}

		b.WriteString(dsn[j:start])
		if isPasswordKey(dsn[j:keyEnd]) {
			b.WriteString(Redacted)
		} else {
			b.WriteString(dsn[start:end])
		}
		i = end
	}
}

// valueEnd возвращает конец значения, начинающегося с позиции i.
func valueEnd(s string, i int) (int, bool) {
	if i < len(s) && s[i] == '\'' {
		for i++; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case '\'':
				return i + 1, true
			}
		}
		return 0, false
	}
	for i < len(s) && !isSpace(s[i]) {
		if s[i] == '\\' {
			i++
		}
		i++
	}
	return min(i, len(s)), true
}

func skipSpaces(s string, i int) int {
	for i < len(s) && isSpace(s[i]) {
		i++
	}
	return i
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// redactURL скрывает пароль учётных данных и параметры-пароли в query. Границы
// частей берёт url.Parse, а не поиск символов: пароль с неэкранированными «/»,
// «?» или «#» иначе резался бы по ним, и хвост пароля печатался бы как путь
// или параметры. Строку, которую url.Parse не принял, на части делить нечем,
// и она скрывается целиком.
//
// Принятая строка тоже скрывается целиком, если граница пароля в ней не та,
// что видит разбор: «@» вне учётных данных (AtOutsideUserinfo) или два «@» в
// учётных данных PostgreSQL (PostgresUserinfoAmbiguous).
//
// Фрагмент скрывается: в строке подключения его не бывает, и «#» в ней —
// неэкранированный символ пароля из query, а фрагмент — хвост пароля. У
// адреса redis скрывается и параметр, которого драйвер не знает
// (redisParamKnown): им становится хвост пароля после неэкранированного «&».
func redactURL(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || AtOutsideUserinfo(u) || PostgresUserinfoAmbiguous(dsn) {
		return Redacted
	}
	var known func(key string) bool
	if scheme := DSNScheme(dsn); redisSchemes[scheme] {
		known = func(key string) bool { return redisParamKnown(scheme, key) }
	}
	u.RawQuery = redactQuery(u.RawQuery, known)
	fragment := ""
	if strings.Contains(dsn, "#") {
		fragment = "#" + Redacted
	}
	u.Fragment, u.RawFragment = "", ""
	if _, has := u.User.Password(); !has {
		return u.String() + fragment
	}

	// Пароль подставляется после сборки строки, а не через url.UserPassword:
	// там он был бы экранирован, и вместо отметки читатель увидел бы
	// процентную кашу. Остальное собирает сам url.URL — тем же правилом, что
	// url.URL.Redacted.
	u.User = url.User(u.User.Username())
	full := u.String()
	head := u.Scheme + "://" + u.User.String()
	return head + ":" + Redacted + full[len(head):] + fragment
}

// redactMySQL разбирает нотацию go-sql-driver тем же правилом, что сам
// драйвер: имя базы — после последнего «/», учётные данные — до последнего «@»
// перед ним, пароль — после первого «:». Пароль может содержать и «@», и «/»,
// и «?» — такие пароли выдаёт панель управления СУБД. Строка без «@» — путь к
// файлу SQLite или адрес без пользователя: скрывать в ней нечего, кроме
// параметра-пароля.
func redactMySQL(dsn string) string {
	limit := strings.LastIndex(dsn, "/")
	if limit < 0 {
		limit = len(dsn)
	}
	at := strings.LastIndex(dsn[:limit], "@")
	if at < 0 {
		return withQueryRedacted(dsn)
	}
	if !mysqlAddress.MatchString(dsn[at+1 : limit]) {
		// За «@» не адрес драйвера — значит, «@» и «/» стоят не там, где их
		// ждёт это правило, и граница пароля неизвестна.
		return Redacted
	}
	if colon := strings.Index(dsn[:at], ":"); colon >= 0 {
		dsn = dsn[:colon+1] + Redacted + dsn[at:]
	}
	return withQueryRedacted(dsn)
}

// mysqlAddress — то, что go-sql-driver ждёт между учётными данными и именем
// базы: сеть и адрес в скобках, любая часть может отсутствовать.
var mysqlAddress = regexp.MustCompile(`^[a-z0-9]*(\(.*\))?$`)

// withQueryRedacted скрывает параметры-пароли после первого «?».
func withQueryRedacted(dsn string) string {
	base, query, found := strings.Cut(dsn, "?")
	if !found {
		return dsn
	}
	return base + "?" + redactQuery(query, nil)
}

// redactQuery подменяет значение параметра, названного паролем: у PostgreSQL
// пароль передают и так, а не только в учётных данных. Порядок параметров
// сохраняется — строка обязана остаться узнаваемой. Имя сравнивается
// декодированным: pgx декодирует ключ («pass%77ord=» — это password), и
// параметр с ключом, который не декодируется, скрывается тоже — что он
// значит для драйвера, сказать нельзя. Параметр без «=» и, если known
// задана, параметр, которого она не знает, скрываются целиком: это хвост
// пароля после неэкранированного «&».
func redactQuery(query string, known func(key string) bool) string {
	if query == "" {
		return ""
	}
	params := strings.Split(query, "&")
	for i, p := range params {
		key, _, found := strings.Cut(p, "=")
		decoded, err := url.PathUnescape(key)
		switch {
		case p == "":
		case !found || known != nil && (err != nil || !known(decoded)):
			params[i] = Redacted
		case err != nil || isPasswordKey(decoded):
			params[i] = key + "=" + Redacted
		}
	}
	return strings.Join(params, "&")
}

func isPasswordKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "password") || lower == "passwd" || lower == "pwd"
}
