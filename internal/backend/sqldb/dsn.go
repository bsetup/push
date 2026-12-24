package sqldb

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"bsetup-push/internal/config"
)

// mysqlDSN нормализует регистр схемы: иначе драйвер принимает MySQL://
// за имя пользователя (RFC 3986 §3.1).
func mysqlDSN(dsn string) (string, error) {
	if config.DSNScheme(dsn) != "mysql" {
		return dsn, nil
	}

	u, err := url.Parse(dsn)
	if err != nil || config.AtOutsideUserinfo(u) {
		// url.Error и его Err могут содержать фрагменты пароля; в отказ их
		// передавать нельзя (NFR-22).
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

// errUnparsedDSN не цитирует отказ разбора: неизвестную границу пароля
// нельзя надёжно отредактировать (NFR-22).
func errUnparsedDSN(driver string) error {
	return fmt.Errorf("sqldb: строка подключения %s не разобрана как URL; символы «/ ? # @ %%» в пароле "+
		"записываются как %%2F %%3F %%23 %%40 %%25", driver)
}

// postgresRefusal берёт причину из копии ошибки с пустой строкой подключения,
// чтобы не раскрыть пароль (NFR-22).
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

// postgresDSN отвергает URL, где pgx может принять часть пароля за хост
// или имя базы; остальные ошибки разбора обрабатывает postgresRefusal.
// Схема приводится к нижнему регистру: pgx иначе не узнаёт URL.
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
