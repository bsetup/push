package sqldb

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"bsetup-push/internal/config"
)

// Разбор строк подключения MySQL и PostgreSQL и отказы разбора. Различия
// диалектов в запросах и строка подключения — разные заботы (NFR-03). Ни
// строка, ни её фрагмент в текст отказа не попадают (NFR-22).

// mysqlDSN приводит адрес вида mysql://user:pass@host:3306/db к нотации
// go-sql-driver (user:pass@tcp(host:3306)/db). URL допустим потому, что так
// строка подключения записана в документации (site/content/docs/configuration/dsn.md), а
// сам драйвер понимает только свою нотацию. Схема — в любом регистре (RFC 3986
// §3.1): MySQL:// go-sql-driver иначе читал бы как имя пользователя «MySQL».
func mysqlDSN(dsn string) (string, error) {
	if config.DSNScheme(dsn) != "mysql" {
		return dsn, nil
	}

	u, err := url.Parse(dsn)
	if err != nil || config.AtOutsideUserinfo(u) {
		// Ни строка, ни ошибка разбора в текст отказа не попадают: *url.Error
		// цитирует строку целиком, а его Err — её фрагмент (`invalid port
		// ":pa" after host` — начало пароля с «/»). Отказ уходит в journald на
		// каждом перезапуске юнита (NFR-22).
		return "", errUnparsedDSN(DriverMySQL)
	}

	var b strings.Builder
	if u.User != nil {
		b.WriteString(u.User.Username())
		if password, ok := u.User.Password(); ok {
			b.WriteString(":" + password)
		}
		b.WriteString("@")
	}
	host := u.Host
	if u.Port() == "" {
		host += ":3306"
	}
	b.WriteString("tcp(" + host + ")/" + strings.TrimPrefix(u.Path, "/"))
	if u.RawQuery != "" {
		b.WriteString("?" + u.RawQuery)
	}
	return b.String(), nil
}

// errUnparsedDSN — отказ разбора строки подключения. Текст постоянный: граница
// пароля в неразобранной строке неизвестна, и надёжно отредактировать её
// нельзя, поэтому ни строка, ни ошибка разборщика с её фрагментами в текст не
// попадают (NFR-22). Вместо них названа самая частая причина.
func errUnparsedDSN(driver string) error {
	return fmt.Errorf("sqldb: строка подключения %s не разобрана как URL; символы «/ ? # @ %%» в пароле "+
		"записываются как %%2F %%3F %%23 %%40 %%25", driver)
}

// postgresRefusal переводит отказ разбора pgx в текст без строки подключения.
// Отказ постоянный, но у каждой формы свой: у URL подсказка про экранирование,
// у ключ=значение — про кавычки. Если строка разобралась, а pgx отверг её
// параметр (sslmode, connect_timeout, target_session_attrs), он называет
// причину без самой строки, и подсказка про пароль только сбивала бы с толку.
// Причина берётся из копии отказа с пустой строкой подключения: пароля в ней
// нет по построению.
func postgresRefusal(err error) error {
	var pce *pgconn.ParseConfigError
	if !errors.As(err, &pce) {
		return errUnparsedDSN(DriverPostgres)
	}
	bare := *pce
	bare.ConnString = ""
	reason := strings.TrimPrefix(bare.Error(), "cannot parse ``: ")
	switch {
	case strings.HasPrefix(reason, "failed to parse as URL"):
		return errUnparsedDSN(DriverPostgres)
	case strings.HasPrefix(reason, "failed to parse as keyword/value"):
		return errors.New("sqldb: строка подключения postgres в форме ключ=значение не разобрана; значение с пробелом, " +
			"«'» или «\\» записывается в одинарных кавычках, а «'» и «\\» внутри него — через «\\»")
	}
	return fmt.Errorf("sqldb: строка подключения postgres разобрана, но параметр отвергнут: %s", reason)
}

// postgresDSN пропускает строку к pgx как есть, кроме двух случаев, где pgx
// разбирает её успешно, но граница пароля у него не та, что видит url.Parse.
// Первый случай — URL, в котором «@» стоит вне учётных данных: пароль, начатый
// «/», pgx делает путём и печатает хвост пароля как имя базы
// (`database=<хвост>@…`). Второй — URL с двумя «@» до первого «/»: pgx режет
// учётные данные по первому, и хвост пароля становится именем хоста
// (`lookup <хвост>@127.0.0.1`). Строки, которых url.Parse не принимает,
// остаются pgx: его отказ разбора подменяет postgresPool (postgresRefusal), а
// многоадресные URL, которые pgx понимает, а url.Parse нет, отвергать нельзя.
//
// Схему pgx узнаёт только строчной: Postgres:// он разбирал бы как
// ключ=значение и подключался бы к сокету по умолчанию, а не к адресу из
// строки. Схема регистра не различает (RFC 3986 §3.1), и к pgx она уходит
// приведённой. У формы ключ=значение схемы нет (DSNScheme — пустая), и она
// уходит pgx неизменной: «://» в значении ключа (sslrootcert=file:///…) и «@/»
// в пароле URL-адресом строку не делают.
func postgresDSN(dsn string) (string, error) {
	scheme := config.DSNScheme(dsn)
	if scheme == "" {
		return dsn, nil
	}
	if config.PostgresUserinfoAmbiguous(dsn) {
		return "", errUnparsedDSN(DriverPostgres)
	}
	if u, err := url.Parse(dsn); err == nil && config.AtOutsideUserinfo(u) {
		return "", errUnparsedDSN(DriverPostgres)
	}
	if scheme == "postgres" || scheme == "postgresql" {
		return scheme + dsn[len(scheme):], nil
	}
	return dsn, nil
}
