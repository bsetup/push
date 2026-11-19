package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"bsetup-push/internal/config"
)

// Передача окружения от подкоманды reload работающему serve (FR-57,
// ADR-0070). Окружение работающего процесса снаружи не меняется, а systemd
// запускает ExecReload со свежим: заново прочитанным EnvironmentFile, после
// daemon-reload — и с Environment= дроп-инов. Подкоманда оставляет снимок своих
// переменных BSPUSH_ файлом в RuntimeDirectory юнита и шлёт SIGHUP; процесс
// забирает файл, читает, удаляет его и перечитывает конфигурацию с этим
// снимком.

// handoffFile — имя файла передачи в каталоге RUNTIME_DIRECTORY; takenSuffix —
// суффикс файла, забранного процессом на чтение; tempPattern — шаблон
// временного файла, которым подкоманда reload пишет снимок.
const (
	handoffFile = "reload.json"
	takenSuffix = ".taken"
	tempPattern = "." + handoffFile + "-*"
)

// maxHandoffBytes — предел файла передачи (ADR-0070, п. 4). Снимок — только
// переменные BSPUSH_ процесса; файл в мегабайт снимком быть не может, и читать
// его в память целиком незачем.
const maxHandoffBytes = 1 << 20

// environment — снимок переменных BSPUSH_: по нему процесс перечитывает
// конфигурацию. Значения — секрет наравне с файлом конфигурации: в них ключи
// арендаторов (NFR-22).
type environment map[string]string

// snapshotEnv — снимок переменных BSPUSH_ из перечня окружения environ.
func snapshotEnv(environ []string) environment {
	env := environment{}
	for _, kv := range environ {
		if name, value, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, config.EnvPrefix) {
			env[name] = value
		}
	}
	return env
}

func (e environment) lookup(name string) (string, bool) {
	value, ok := e[name]
	return value, ok
}

// list — перечень снимка в форме os.Environ, по имени: по нему загрузка
// предупреждает о переменных, не подошедших ни к одному ключу.
func (e environment) list() []string {
	out := make([]string, 0, len(e))
	for name, value := range e {
		out = append(out, name+"="+value)
	}
	slices.Sort(out)
	return out
}

// HandOff оставляет снимок переменных BSPUSH_ перечня environ работающему serve
// в dir/reload.json и зовёт signal — сигнал этому процессу. Файл пишется
// атомарно, временным файлом в том же каталоге и переименованием, чтобы
// процесс не прочёл его наполовину, и с правами 0600: в снимке ключи
// арендаторов. Не дошедший сигнал файла не оставляет: его подхватил бы
// следующий SIGHUP, посланный не подкомандой reload. Если не вышло удалить и
// файл, ошибка удаления идёт рядом с ошибкой сигнала: reload называет обе, и
// эксплуатант знает, что файл надо удалить самому.
func HandOff(dir string, environ []string, signal func() error) error {
	body, err := json.Marshal(snapshotEnv(environ))
	if err != nil {
		return fmt.Errorf("снимок окружения: %w", err)
	}
	path := filepath.Join(dir, handoffFile)
	if err := writeAtomically(dir, path, body); err != nil {
		return fmt.Errorf("передача окружения %s: %w", path, err)
	}
	if err := signal(); err != nil {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return errors.Join(err, fmt.Errorf("передача окружения не удалена — её возьмёт следующий SIGHUP: %w", rmErr))
		}
		return err
	}
	return nil
}

// writeAtomically пишет body в path через временный файл каталога dir.
func writeAtomically(dir, path string, body []byte) (err error) {
	tmp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(body); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// takeHandoff забирает, читает и удаляет файл передачи каталога dir. При
// found = false файла нет, и перечитывание идёт с действующим снимком.
//
// Файл сначала забирается переименованием в reload.json.taken: подкоманда
// reload, запущенная следом, кладёт свой снимок под именем reload.json, и
// удаление после чтения иначе могло бы снести уже его, а новое окружение
// пропало бы молча. Забранный файл удаляется и тогда, когда он не разобран:
// второй SIGHUP иначе споткнулся бы о тот же файл. Не удалённый файл —
// отказ: следующий SIGHUP, посланный не подкомандой reload, взял бы
// окружение, которое ему никто не передавал.
func takeHandoff(dir string) (env environment, found bool, err error) {
	path := filepath.Join(dir, handoffFile)
	taken := path + takenSuffix
	if err = os.Rename(path, taken); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("передача окружения %s не забрана: %w", path, err)
	}
	body, err := readHandoff(taken)
	if rmErr := os.Remove(taken); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		return nil, true, fmt.Errorf("передача окружения %s не удалена: %w", taken, rmErr)
	}
	if err != nil {
		return nil, true, fmt.Errorf("передача окружения %s: %w", path, err)
	}
	env, err = parseHandoff(body)
	if err != nil {
		return nil, true, fmt.Errorf("передача окружения %s: %w", path, err)
	}
	return env, true, nil
}

// readHandoff читает файл передачи не больше maxHandoffBytes — только обычный
// файл и не по символической ссылке. Открытие не ждёт: FIFO на месте файла
// иначе держал бы без срока единственную горутину перечитывания, а ссылка
// увела бы чтение из каталога передачи.
func readHandoff(path string) ([]byte, error) {
	//nolint:gosec // G304: каталог — RUNTIME_DIRECTORY юнита, имя файла — своё
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("не обычный файл (%s) — это не снимок окружения", info.Mode().Type())
	}
	body, err := io.ReadAll(io.LimitReader(f, maxHandoffBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxHandoffBytes {
		return nil, fmt.Errorf("файл больше %d байт — это не снимок окружения", maxHandoffBytes)
	}
	return body, nil
}

// errNotSnapshot — снимок не разобран. Текст постоянный: отказ encoding/json
// цитирует знак значения, а в значениях ключи (NFR-22, ср.
// internal/config/parse_errors.go); место отказа называется смещением в байтах.
var errNotSnapshot = errors.New("ожидается объект JSON со строковыми значениями")

// parseHandoff разбирает снимок: объект JSON со строковыми значениями и только
// переменными BSPUSH_. Значения в текст отказа не попадают — в них ключи
// (NFR-22).
func parseHandoff(body []byte) (environment, error) {
	var env environment
	if err := json.Unmarshal(body, &env); err != nil {
		var syntax *json.SyntaxError
		var kind *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syntax):
			return nil, fmt.Errorf("%w: не разобран, байт %d", errNotSnapshot, syntax.Offset)
		case errors.As(err, &kind):
			return nil, fmt.Errorf("%w: не тот тип значения, байт %d", errNotSnapshot, kind.Offset)
		}
		return nil, errNotSnapshot
	}
	if env == nil {
		return nil, fmt.Errorf("%w, а не null", errNotSnapshot)
	}
	for name := range env {
		if !strings.HasPrefix(name, config.EnvPrefix) {
			return nil, fmt.Errorf("переменная %q — не %s…: конфигурация её не читает, и в снимке её быть не может",
				name, config.EnvPrefix)
		}
	}
	return env, nil
}

// removeStaleHandoff удаляет то, что осталось в каталоге передачи от прошлого
// запуска: reload.json — окружение, переданное прошлому процессу, этому никто
// не передавал; reload.json.taken — забранный, но не удалённый упавшим
// процессом; временные файлы подкоманды reload, упавшей посреди записи. Под
// systemd каталог RuntimeDirectory и так создаётся заново на каждый запуск;
// остаток возможен при запуске вне юнита с тем же каталогом.
func removeStaleHandoff(dir string, log *slog.Logger) {
	if dir == "" {
		return
	}
	temps, err := filepath.Glob(filepath.Join(dir, tempPattern))
	if err != nil {
		temps = nil // шаблон постоянный и разбирается всегда
	}
	paths := append([]string{filepath.Join(dir, handoffFile), filepath.Join(dir, handoffFile+takenSuffix)}, temps...)
	for _, path := range paths {
		switch err := os.Remove(path); {
		case err == nil:
			log.Warn("передача окружения прошлого запуска удалена", slog.String("file", path))
		case !errors.Is(err, fs.ErrNotExist):
			log.Error("передача окружения прошлого запуска не удалена", slog.String("file", path), slog.Any("error", err))
		}
	}
}
