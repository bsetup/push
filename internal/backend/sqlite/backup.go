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

// Копия файла базы перед миграцией схемы (ADR-0072). Миграция необратима:
// схему, записанную новее программы, предыдущая версия не открывает
// (ADR-0034), и откат версии после миграции — это возврат файла. Поэтому
// миграция существующей схемы начинается только со снятой копии, а копия, не
// снятая по любой причине, — отказ миграции.
//
// Копию снимает VACUUM INTO: он читает базу одной транзакцией чтения, вместе с
// журналом WAL, и копия согласована, даже если в файл в это же время пишут.
// Копирование файла целиком (cp) этого не даёт: страницы, ещё не перенесённые
// из -wal, в копию не попали бы.

// maxCopySuffix — до какого номера перебирается имя копии, если оно занято.
// Две миграции одного компонента с одной версии в одну секунду бывают только у
// двух процессов на одном файле — это не поддерживается, но и тогда
// процессы не должны отказывать друг другу.
const maxCopySuffix = 16

// copyTimeLayout — время в имени копии: UTC, без разделителей, которые
// пришлось бы экранировать в оболочке.
const copyTimeLayout = "20060102T150405Z"

// backup — решение о копии, принятое попыткой миграции до блокировки.
type backup struct {
	// from — версия схемы, о копии которой решено: копия снята или у базы нет
	// файла. Ноль — решения нет, и под блокировкой мигрировать нельзя.
	from int
	// path — файл копии этой попытки; пустой — копии нет.
	path string
}

// backupBeforeMigration снимает копию файла базы перед миграцией схемы
// компонента с версии from до to и пишет о ней в журнал. У базы без файла (в
// памяти, временной) копировать нечего: решение тоже пишется в журнал.
//
// После копии версия читается снова. Версии только растут, поэтому та же
// версия после копии значит, что и копия снята с неё. Другая — схему во время
// копии мигрировал сосед, и копия могла снять уже новую схему под именем
// старой: она удаляется, а решение оставляется блокировке миграции.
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

// drop удаляет копию попытки, которая не мигрировала схему: транзакция
// откатилась, файл базы тот же, что в копии, а следующий старт снимет свою.
// Иначе каждый перезапуск после отказа миграции оставлял бы рядом с базой ещё
// одну её копию, пока не кончится место.
func (b backup) drop(component string, log *slog.Logger) {
	if b.path == "" {
		return
	}
	if discardCopy(b.path, "миграция схемы не выполнена", log) {
		log.Info("копия базы удалена: миграция схемы не выполнена, файл базы прежний",
			slog.String("component", component), slog.String("path", b.path))
	}
}

// copyRefusal — отказ миграции без копии. Схема остаётся прежней версии:
// отказ случается до транзакции миграции.
func copyRefusal(component string, cause error) error {
	return fmt.Errorf("sqlite: копия базы перед миграцией схемы %s не снята: %w; миграция не выполнена",
		component, cause)
}

// databaseFile — путь к основному файлу базы так, как его открыл SQLite;
// пустой — у базы в памяти и временной.
func databaseFile(ctx context.Context, db *sql.DB) (string, error) {
	var file string
	err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file)
	return file, err
}

// takeCopy снимает копию в новый файл рядом с базой и сбрасывает её на диск.
// Неудачная копия удаляется — она не годится для отката и только занимала бы
// место.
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
	// VACUUM INTO не идёт внутри транзакции, поэтому копия — до транзакции
	// миграции. В пустой файл он пишет, в непустой — отказывает.
	if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, name); err != nil {
		return "", 0, err
	}
	size, err := syncCopy(name, log)
	if err != nil {
		return "", 0, err
	}
	return name, size, nil
}

// reserveCopy занимает имя копии рядом с файлом базы —
// <файл>.<компонент>-v<версия>-<время UTC>.bak, а при занятом имени — с номером
// перед .bak — и создаёт под ним пустой файл. O_EXCL отдаёт имя одной
// миграции: чужую копию она не перепишет и при отказе не удалит. Права — не
// шире, чем у файла базы (их ещё урезает umask): в копии те же данные.
func reserveCopy(file, component string, from int, now time.Time) (*os.File, error) {
	perm := fs.FileMode(0o600)
	if info, err := os.Stat(file); err == nil {
		perm = info.Mode().Perm()
	}
	base := fmt.Sprintf("%s.%s-v%d-%s", file, component, from, now.UTC().Format(copyTimeLayout))
	name := base + ".bak"
	for n := 2; ; n++ {
		//nolint:gosec // G304: каталог — каталог базы из конфигурации оператора, имя — своё
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil || !errors.Is(err, fs.ErrExist) || n > maxCopySuffix {
			return f, err
		}
		name = base + "-" + strconv.Itoa(n) + ".bak"
	}
}

// syncCopy сбрасывает копию и запись о ней в каталоге на диск и возвращает её
// размер. Сам VACUUM INTO сбрасывает копию при synchronous NORMAL и FULL базы
// — умолчание драйвера NORMAL, — но не при synchronous(OFF) из строки
// подключения, а запись в каталоге не сбрасывает никогда: после сбоя питания
// миграция, уже записанная в файл базы, осталась бы без копии. Каталог,
// который сброса не умеет (EINVAL, ENOTSUP — FUSE, 9p), — предупреждение, а не
// отказ: так с ним обходится и сам SQLite.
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

// discardCopy удаляет копию, которая не годится или не нужна; why — причина
// для журнала. Не удалилась — запись error: лишний файл .bak рядом с базой
// легко принять за годную копию, а место он занимает так же.
func discardCopy(name, why string, log *slog.Logger) bool {
	err := os.Remove(name)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	log.Error("копия базы не удалена: удалите её вручную",
		slog.String("path", name), slog.String("reason", why), slog.Any("error", err))
	return false
}
