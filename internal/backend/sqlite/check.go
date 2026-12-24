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

// quick_check большой базы может превысить TimeoutStartSec systemd.
var quickCheckLimit int64 = 64 << 20

// _quick_check обрабатывает приложение, а не драйвер SQLite.
const quickCheckParam = "_quick_check"

type integrity int

const (
	integrityAuto integrity = iota
	integrityAlways
	integrityNever
)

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
			// Неизвестный размер считаем большим: пропуск лучше отказа старта.
			return nil //nolint:nilerr // неизвестный размер — пропуск проверки, см. комментарий выше
		}
	}
	if err := quickCheck(ctx, db); err != nil {
		return fmt.Errorf("sqlite: база %q повреждена: %w", path, err)
	}
	return nil
}

// SQLite молча открывает файл только для чтения; нужна пробная запись.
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

func filePath(dsn string) string {
	path, _, _ := strings.Cut(dsn, "?")
	return strings.TrimPrefix(path, "file:")
}
