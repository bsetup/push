package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// VACUUM INTO включает WAL; простая копия файла пропустила бы страницы.

const maxCopySuffix = 16

const copyTimeLayout = "20060102T150405Z"

type backup struct {
	// from == 0: решения о копии нет, мигрировать нельзя.
	from int
	path string
}

// Смена версии во время копирования делает имя копии недостоверным.
func backupBeforeMigration(
	ctx context.Context,
	db *sql.DB,
	component string,
	from int,
	to int,
	log *slog.Logger,
) (backup, error) {
	file, err := databaseFile(ctx, db)
	if err != nil {
		return backup{}, copyRefusal(component, fmt.Errorf("путь к файлу базы: %w", err))
	}
	if file == "" {
		log.Info("копия базы перед миграцией схемы не снимается: у базы нет файла",
			slog.String("component", component), slog.Int("from", from), slog.Int("to", to))
		return backup{from: from}, nil
	}
	name, size, err := takeCopy(ctx, db, file, component, from, log)
	if err != nil {
		return backup{}, copyRefusal(component, err)
	}
	now, err := readVersion(ctx, db, component)
	if err != nil {
		discardCopy(name, "версия схемы после копии не прочитана", log)
		return backup{}, copyRefusal(component, fmt.Errorf("версия схемы после копии: %w", err))
	}
	if now != from {
		if discardCopy(name, "схему во время копии мигрировал другой процесс", log) {
			log.Info("копия базы удалена: схему во время копии мигрировал другой процесс",
				slog.String("component", component), slog.Int("from", from), slog.Int("now", now),
				slog.String("path", name))
		}
		return backup{}, nil
	}
	log.Info("копия базы снята перед миграцией схемы; она хранится, пока её не удалит администратор",
		slog.String("component", component), slog.Int("from", from), slog.Int("to", to),
		slog.String("path", name), slog.Int64("bytes", size))
	return backup{from: from, path: name}, nil
}

func (b backup) drop(component string, log *slog.Logger) {
	if b.path == "" {
		return
	}
	if discardCopy(b.path, "миграция схемы не выполнена", log) {
		log.Info("копия базы удалена: миграция схемы не выполнена, файл базы прежний",
			slog.String("component", component), slog.String("path", b.path))
	}
}

func copyRefusal(component string, cause error) error {
	return fmt.Errorf("sqlite: копия базы перед миграцией схемы %s не снята: %w; миграция не выполнена",
		component, cause)
}

// SQLite возвращает пустой путь для временной базы и базы в памяти.
func databaseFile(ctx context.Context, db *sql.DB) (string, error) {
	var file string
	err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file)
	return file, err
}

func takeCopy(
	ctx context.Context,
	db *sql.DB,
	file string,
	component string,
	from int,
	log *slog.Logger,
) (_ string, _ int64, err error) {
	f, err := reserveCopy(file, component, from, time.Now())
	if err != nil {
		return "", 0, err
	}
	name := f.Name()
	defer func() {
		if err != nil {
			discardCopy(name, "копия не снята целиком", log)
		}
	}()
	if err = f.Close(); err != nil {
		return "", 0, err
	}
	// VACUUM INTO нельзя выполнить внутри транзакции.
	if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, name); err != nil {
		return "", 0, err
	}
	size, err := syncCopy(name, log)
	if err != nil {
		return "", 0, err
	}
	return name, size, nil
}

// O_EXCL защищает чужую копию; права не шире прав базы.
func reserveCopy(file, component string, from int, now time.Time) (*os.File, error) {
	perm := fs.FileMode(0o600)
	if info, err := os.Stat(file); err == nil {
		perm = info.Mode().Perm()
	}
	base := fmt.Sprintf("%s.%s-v%d-%s", file, component, from, now.UTC().Format(copyTimeLayout))
	name := base + ".bak"
	for n := 2; ; n++ {
		//nolint:gosec // G304: каталог базы из конфигурации оператора, имя своё
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil || !errors.Is(err, fs.ErrExist) || n > maxCopySuffix {
			return f, err
		}
		name = base + "-" + strconv.Itoa(n) + ".bak"
	}
}

// VACUUM INTO не сбрасывает каталог никогда, а файл — при synchronous=OFF.
func syncCopy(name string, log *slog.Logger) (int64, error) {
	f, err := os.Open(name) //nolint:gosec // G304: копия, только что снятая рядом с базой
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }() // открыт на чтение: закрытие ничего не сбрасывает
	if err = f.Sync(); err != nil {
		return 0, fmt.Errorf("сброс копии на диск: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	dir, err := os.Open(filepath.Dir(name))
	if err != nil {
		return 0, err
	}
	defer func() { _ = dir.Close() }()
	switch err = dir.Sync(); {
	case err == nil:
	case errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported):
		log.Warn("каталог копии базы не сброшен на диск: файловая система этого не умеет",
			slog.String("path", name), slog.Any("error", err))
	default:
		return 0, fmt.Errorf("сброс каталога копии на диск: %w", err)
	}
	return info.Size(), nil
}

func discardCopy(name, why string, log *slog.Logger) bool {
	err := os.Remove(name)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	log.Error("копия базы не удалена: удалите её вручную",
		slog.String("path", name), slog.String("reason", why), slog.Any("error", err))
	return false
}
