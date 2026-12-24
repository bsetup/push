package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"strings"
)

// Без shm immutable не создаёт файл; с shm чтение видит WAL процесса.
func OpenReadOnly(ctx context.Context, dsn string, p Pool) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("sqlite: пустая строка подключения — драйверу нужен путь к файлу базы")
	}
	p = p.withDefaults()
	path := filePath(dsn)

	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf(
			"sqlite: файла базы %q нет — открытие только на чтение базы не создаёт, её заводит serve",
			path,
		)
	case err != nil:
		return nil, fmt.Errorf("sqlite: файл базы %q: %w", path, err)
	case info.IsDir():
		return nil, fmt.Errorf("sqlite: %q — каталог, а не файл базы", path)
	}

	q := url.Values{}
	q.Set("mode", "ro")
	if walWithoutReaders(path) {
		q.Set("immutable", "1")
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", p.OpTimeout.Milliseconds()))
	uri := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()

	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, fmt.Errorf("sqlite: открытие базы %q на чтение: %w", path, err)
	}
	p.configure(db)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: база %q недоступна на чтение: %w", path, err)
	}
	return db, nil
}

// Режим WAL обозначен значением 2 в байтах заголовка 18 и 19.
func walWithoutReaders(path string) bool {
	f, err := os.Open(path) //nolint:gosec // G304: путь — строка подключения из конфигурации оператора
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	header := make([]byte, 20)
	if _, err = io.ReadFull(f, header); err != nil {
		return false
	}
	if header[18] != 2 || header[19] != 2 {
		return false
	}
	_, err = os.Stat(path + "-shm")
	return errors.Is(err, fs.ErrNotExist)
}

func CheckVersion(ctx context.Context, db querier, component string, steps [][]string) error {
	want := len(steps)
	v, err := readVersion(ctx, db, component)
	switch {
	case err != nil:
		return fmt.Errorf("sqlite: схема %s не заведена — открытие только на чтение её не заводит, это делает serve: %w",
			component, err)
	case v > want:
		return NewerSchema(component, v, want)
	case v < want:
		return fmt.Errorf("sqlite: схема %s версии %d, а программа ждёт %d — миграцию делает serve, "+
			"открытие только на чтение схему не меняет", component, v, want)
	}
	return nil
}
