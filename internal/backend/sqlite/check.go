package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
)

// Проверки файла базы при старте: запись и целостность. Без них файл только
// для чтения и файл с испорченными страницами проходили бы и старт, и
// /readyz: первый отказывал бы на каждой публикации, второй на чтении
// истории.

// quickCheckLimit — до какого размера файла quick_check идёт при каждом
// старте сам. Проверка читает базу целиком, и на большой базе она отняла бы у
// старта столько времени, что systemd счёл бы его зависшим (TimeoutStartSec);
// больший файл проверяется по флагу _quick_check=1 в строке подключения.
// Переменная, а не константа: тесту не нужен файл размером с предел.
var quickCheckLimit int64 = 64 << 20

// quickCheckParam — параметр строки подключения: 1 — проверять всегда, 0 —
// никогда, без него — только файл не больше quickCheckLimit. Параметр
// принадлежит bsetup-pushd: modernc.org/sqlite его не знает, и драйверу он не
// передаётся.
const quickCheckParam = "_quick_check"

// integrity — когда проверять целостность файла при старте.
type integrity int

const (
	integrityAuto integrity = iota
	integrityAlways
	integrityNever
)

// integrityMode вынимает из строки подключения флаг проверки целостности.
func integrityMode(dsn string) (integrity, string, error) {
	path, query, found := strings.Cut(dsn, "?")
	if !found {
		return integrityAuto, dsn, nil
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return integrityAuto, "", fmt.Errorf("sqlite: разбор параметров строки подключения: %w", err)
	}
	if !q.Has(quickCheckParam) {
		return integrityAuto, dsn, nil
	}
	var mode integrity
	switch v := q.Get(quickCheckParam); strings.ToLower(v) {
	case "1", "true", "on", "yes":
		mode = integrityAlways
	case "0", "false", "off", "no":
		mode = integrityNever
	default:
		return integrityAuto, "", fmt.Errorf("sqlite: %s=%q — допустимы 1 и 0", quickCheckParam, v)
	}
	q.Del(quickCheckParam)
	if len(q) == 0 {
		return mode, path, nil
	}
	return mode, path + "?" + q.Encode(), nil
}

// prepare приводит схему к актуальной и проверяет файл: пробная запись и
// quick_check. log — журнал записи о копии базы перед миграцией (ADR-0072).
func prepare(
	ctx context.Context,
	db *sql.DB,
	dsn string,
	check integrity,
	log *slog.Logger,
) error {
	if err := Migrate(ctx, db, componentStore, storeSteps, log); err != nil {
		return err
	}
	path := filePath(dsn)
	if err := probeWrite(ctx, db); err != nil {
		return fmt.Errorf("sqlite: файл базы %q не принимает запись: %w", path, err)
	}
	if check == integrityNever {
		return nil
	}
	if check == integrityAuto {
		info, err := os.Stat(path)
		if err != nil || info.Size() > quickCheckLimit {
			// Размер неизвестен или велик: проверка — по флагу. Неизвестный размер
			// приравнен к большому файлу: отказ старта из-за невозможности оценить
			// цену проверки хуже её пропуска.
			return nil //nolint:nilerr // неизвестный размер — пропуск проверки, см. комментарий выше
		}
	}
	if err := quickCheck(ctx, db); err != nil {
		return fmt.Errorf("sqlite: база %q повреждена: %w", path, err)
	}
	return nil
}

// probeWrite берёт блокировку записи: пишет строку, ничего в ней не меняя, и
// откатывает транзакцию. Файл, открытый на чтение, SQLite открывает молча, и
// узнать об этом можно только попыткой записи.
func probeWrite(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`UPDATE schema_version SET version = version WHERE component = ?`, componentStore)
	return err
}

// quickCheck — PRAGMA quick_check: проверка страниц и структуры b-деревьев
// без сверки индексов с таблицами. Ответ «ok» — одна строка; иначе строки —
// найденные нарушения.
func quickCheck(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA quick_check(10)`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return errors.New("quick_check: " + strings.Join(problems, "; "))
	}
	return nil
}

// filePath — путь к файлу базы из строки подключения: без параметров и без
// формы URI.
func filePath(dsn string) string {
	path, _, _ := strings.Cut(dsn, "?")
	return strings.TrimPrefix(path, "file:")
}
