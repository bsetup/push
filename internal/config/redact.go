package config

import "strings"

// Redacted — то, чем подменяется секрет во всех текстовых представлениях
// конфигурации (NFR-22). Своя константа, а не заимствованная у tenant.Secret:
// tenant импортирует config, и обратный импорт замкнул бы цикл.
const Redacted = "[скрыто]"

// RedactDSN скрывает пароль в строке подключения, оставляя читаемым адрес:
// эксплуатанту нужно знать, к какому именно серверу подключится процесс, и
// печатать строку целиком ради этого нельзя (NFR-22).
//
// Форм у строки две, и обе разбираются здесь без url.Parse: у mysql своя
// нотация (user:pass@tcp(host:port)/db), которую url.Parse принимает за схему
// с непрозрачной частью, а разводить редакцию по двум путям значило бы завести
// два места, где чинить один недосмотр.
func RedactDSN(dsn string) string {
	return redactQuery(redactCredentials(dsn))
}

// redactCredentials подменяет пароль учётных данных перед адресом. Границу
// «учётные данные / адрес» задаёт последний '@' до начала пути: пароль может
// содержать и '@', и ':', и оба случая встречаются в паролях, сгенерированных
// панелью управления СУБД.
func redactCredentials(dsn string) string {
	start, limit := authority(dsn)
	at := strings.LastIndex(dsn[start:limit], "@")
	if at < 0 {
		return dsn
	}
	at += start

	colon := strings.Index(dsn[start:at], ":")
	if colon < 0 {
		// Пользователь без пароля — скрывать нечего.
		return dsn
	}
	return dsn[:start+colon+1] + Redacted + dsn[at:]
}

// authority возвращает границы части строки, в которой могут стоять учётные
// данные: у URL-формы это участок между "://" и началом пути, у mysql-формы —
// всё до последнего '/', за которым идёт имя базы.
func authority(dsn string) (start, limit int) {
	if i := strings.Index(dsn, "://"); i >= 0 {
		start = i + len("://")
		limit = len(dsn)
		if j := strings.IndexAny(dsn[start:], "/?#"); j >= 0 {
			limit = start + j
		}
		return start, limit
	}
	if i := strings.LastIndex(dsn, "/"); i >= 0 {
		return 0, i
	}
	return 0, len(dsn)
}

// redactQuery подменяет значение параметра, названного паролем: у PostgreSQL
// пароль передают и так, а не только в учётных данных.
func redactQuery(dsn string) string {
	mark := strings.Index(dsn, "?")
	if mark < 0 {
		return dsn
	}

	params := strings.Split(dsn[mark+1:], "&")
	for i, p := range params {
		eq := strings.Index(p, "=")
		if eq < 0 || !isPasswordKey(p[:eq]) {
			continue
		}
		params[i] = p[:eq+1] + Redacted
	}
	return dsn[:mark+1] + strings.Join(params, "&")
}

func isPasswordKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "password") || lower == "passwd" || lower == "pwd"
}
