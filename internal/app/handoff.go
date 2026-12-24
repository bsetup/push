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

const (
	handoffFile = "reload.json"
	takenSuffix = ".taken"
	tempPattern = "." + handoffFile + "-*"
)

const maxHandoffBytes = 1 << 20

// environment содержит секреты арендаторов (NFR-22).
type environment map[string]string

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

func (e environment) list() []string {
	out := make([]string, 0, len(e))
	for name, value := range e {
		out = append(out, name+"="+value)
	}
	slices.Sort(out)
	return out
}

// Атомарная замена защищает читателя от частично записанного снимка.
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

// Переименование перед чтением не даёт удалить новый снимок,
// который параллельный reload положит под прежним именем.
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

// Неблокирующее открытие исключает зависание на FIFO; O_NOFOLLOW
// не позволяет ссылке увести чтение из каталога передачи.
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

// Постоянный текст ошибки не раскрывает значения снимка (NFR-22).
var errNotSnapshot = errors.New("ожидается объект JSON со строковыми значениями")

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

// Вне systemd каталог может содержать снимок прошлого процесса.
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
