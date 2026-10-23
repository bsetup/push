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
// эксплуатанту нужно знать, к какому именно серверу подключится процесс, и
// печатать строку целиком ради этого нельзя (NFR-22).
//
// Форм у строки три, и у каждой своё правило, где кончается пароль: URL
// (redis, postgres, mysql://), ключ=значение PostgreSQL (libpq) и нотация
// go-sql-driver (user:pass@tcp(host:port)/db). Разбор здесь свой, без
// драйверов: config их не импортирует (docs/development.md §4), а драйвер
// понимает только свою форму. Строка, которую не удалось разобрать ни одним
// правилом, скрывается целиком: где в ней пароль, сказать нельзя, а угадывать
// значит однажды угадать неверно (аудит П3-08, П8-03).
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
// или параметры. Строку, которую url.Parse не принял, не примет и драйвер —
// она скрывается целиком.
//
// Принятая строка тоже может быть такой: пароль, начинающийся с «/», «?» или
// «#» (или с цифр перед ними), url.Parse читает как порт и путь, query или
// фрагмент, и «@» с адресом оказывается там же (redis://:/секрет@host/0).
// «@» вне учётных данных значит одно — граница пароля не там, где её видит
// разбор, — и строка скрывается целиком.
func redactURL(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || AtOutsideUserinfo(u) || PostgresUserinfoAmbiguous(dsn) {
		return Redacted
	}
	u.RawQuery = redactQuery(u.RawQuery)
	if _, has := u.User.Password(); !has {
		return u.String()
	}

	// Пароль подставляется после сборки строки, а не через url.UserPassword:
	// там он был бы экранирован, и вместо отметки читатель увидел бы
	// процентную кашу. Остальное собирает сам url.URL — тем же правилом, что
	// url.URL.Redacted.
	u.User = url.User(u.User.Username())
	full := u.String()
	head := u.Scheme + "://" + u.User.String()
	return head + ":" + Redacted + full[len(head):]
}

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
	return base + "?" + redactQuery(query)
}

// redactQuery подменяет значение параметра, названного паролем: у PostgreSQL
// пароль передают и так, а не только в учётных данных. Порядок параметров
// сохраняется — строка обязана остаться узнаваемой. Имя сравнивается
// декодированным: pgx декодирует ключ («pass%77ord=» — это password), и
// параметр с ключом, который не декодируется, скрывается тоже — что он
// значит для драйвера, сказать нельзя (Ф-М2).
func redactQuery(query string) string {
	if query == "" {
		return ""
	}
	params := strings.Split(query, "&")
	for i, p := range params {
		key, _, found := strings.Cut(p, "=")
		if !found {
			continue
		}
		decoded, err := url.PathUnescape(key)
		if err != nil || isPasswordKey(decoded) {
			params[i] = key + "=" + Redacted
		}
	}
	return strings.Join(params, "&")
}

func isPasswordKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "password") || lower == "passwd" || lower == "pwd"
}
