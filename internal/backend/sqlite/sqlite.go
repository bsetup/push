// :memory: не поддерживается: соединения пула получили бы разные базы.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // регистрирует драйвер database/sql "sqlite" для sql.Open
)

type Pool struct {
	OpTimeout    time.Duration
	MaxOpenConns int
}

const (
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// Больший idle pool сохраняет соединения и кэш при волнах докачки.
	maxIdleConns = 10
)

func (p Pool) configure(db *sql.DB) {
	db.SetMaxOpenConns(p.MaxOpenConns)
	db.SetMaxIdleConns(min(maxIdleConns, p.MaxOpenConns))
}

func (p Pool) withDefaults() Pool {
	if p.OpTimeout <= 0 {
		p.OpTimeout = defaultOpTimeout
	}
	if p.MaxOpenConns <= 0 {
		p.MaxOpenConns = defaultMaxOpenConns
	}
	return p
}

func Open(ctx context.Context, dsn string, p Pool) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("sqlite: пустая строка подключения — драйверу нужен путь к файлу базы")
	}
	p = p.withDefaults()
	path, query, _ := strings.Cut(dsn, "?")
	if err := ensureDir(path); err != nil {
		return nil, err
	}
	params, err := withDefaults(query, p)
	if err != nil {
		return nil, fmt.Errorf("sqlite: разбор параметров строки подключения: %w", err)
	}

	db, err := sql.Open("sqlite", path+"?"+params)
	if err != nil {
		return nil, fmt.Errorf("sqlite: открытие базы %q: %w", path, err)
	}
	p.configure(db)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: база %q недоступна: %w", path, err)
	}
	return db, nil
}

func ensureDir(path string) error {
	path = strings.TrimPrefix(path, "file:")
	dir := filepath.Dir(path)
	if dir == "" || dir == "." {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("sqlite: каталог базы %q: %w", dir, err)
	}
	return nil
}

var defaultPragmas = []string{
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"journal_size_limit(67108864)",
}

// SQLite замечает отмену контекста только после busy_timeout.
func withDefaults(query string, p Pool) (string, error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}
	pragmas := append([]string{fmt.Sprintf("busy_timeout(%d)", p.OpTimeout.Milliseconds())}, defaultPragmas...)
	for _, pragma := range pragmas {
		name, _, _ := strings.Cut(pragma, "(")
		if !hasPragma(q["_pragma"], name) {
			q.Add("_pragma", pragma)
		}
	}
	if q.Get("_txlock") == "" {
		q.Set("_txlock", "immediate")
	}
	return q.Encode(), nil
}

func hasPragma(pragmas []string, name string) bool {
	for _, p := range pragmas {
		if strings.HasPrefix(strings.TrimSpace(strings.ToLower(p)), name) {
			return true
		}
	}
	return false
}

func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}
