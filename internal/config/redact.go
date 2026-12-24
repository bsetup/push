package config

import (
	"net/url"
	"regexp"
	"strings"
)

const Redacted = "[скрыто]"

// RedactDSN скрывает неизвестную форму целиком: граница пароля неизвестна.
func RedactDSN(dsn string) string {
	switch {
	case dsn == "":
		return ""
	case keyValueForm.MatchString(dsn):
		// Значение libpq может содержать ://, например sslrootcert=file://….
		return redactKeyValue(dsn)
	case strings.Contains(dsn, "://"):
		return redactURL(dsn)
	default:
		return redactMySQL(dsn)
	}
}

var keyValueForm = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*\s*=`)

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

// Фрагмент может быть хвостом пароля после неэкранированного #.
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

	// url.UserPassword экранировал бы отметку сокрытия.
	u.User = url.User(u.User.Username())
	full := u.String()
	head := u.Scheme + "://" + u.User.String()
	return head + ":" + Redacted + full[len(head):] + fragment
}

// Правило go-sql-driver допускает @, / и ? внутри пароля.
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
		// Неизвестная форма адреса не позволяет определить границу пароля.
		return Redacted
	}
	if colon := strings.Index(dsn[:at], ":"); colon >= 0 {
		dsn = dsn[:colon+1] + Redacted + dsn[at:]
	}
	return withQueryRedacted(dsn)
}

var mysqlAddress = regexp.MustCompile(`^[a-z0-9]*(\(.*\))?$`)

func withQueryRedacted(dsn string) string {
	base, query, found := strings.Cut(dsn, "?")
	if !found {
		return dsn
	}
	return base + "?" + redactQuery(query, nil)
}

// pgx декодирует имена: pass%77ord тоже обозначает пароль.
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
