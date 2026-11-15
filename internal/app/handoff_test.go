package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Передача окружения — файл в каталоге, куда пишет и подкоманда reload, и
// любой, у кого есть права пользователя сервиса. Всё, что не снимок, —
// отказ: значение в текст отказа не попадает (в значениях ключи, NFR-22), а
// файл, который не обычный, не задерживает единственную горутину
// перечитывания.
func TestTakeHandoffRefusesWhatIsNotASnapshot(t *testing.T) {
	// mark — знак значения: разборщик JSON цитирует знак, на котором
	// споткнулся, и отказ передачи его повторять не должен.
	const secret, mark = "секретный-ключ-портала", "Z"
	// Причина отказа — своя у каждого случая: без проверки предела размера
	// усечённый снимок тоже отвергался бы, но уже как неразобранный JSON.
	cases := map[string]struct {
		prepare func(t *testing.T, path string)
		reason  string
	}{
		"переменная вне BSPUSH_": {write(`{"PATH":"/usr/bin"}`), `переменная "PATH"`},
		"null":                   {write(`null`), "а не null"},
		"массив":                 {write(`["BSPUSH_A"]`), "не тот тип значения"},
		"значение не строка":     {write(`{"BSPUSH_TENANT_A_KEY":1}`), "не тот тип значения"},
		"незакрытая строка":      {write(`{"BSPUSH_TENANT_A_KEY":"` + secret), "не разобран"},
		"негодный escape":        {write(`{"BSPUSH_TENANT_A_KEY":"\` + mark + `"}`), "не разобран"},
		"больше мегабайта": {
			write(`{"BSPUSH_A":"` + strings.Repeat("a", maxHandoffBytes) + `"}`), "файл больше 1048576 байт",
		},
		"символическая ссылка": {func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "snapshot.json")
			require.NoErrorf(t, os.WriteFile(target, []byte(`{"BSPUSH_A":"b"}`), 0o600), "цель ссылки")
			require.NoErrorf(t, os.Symlink(target, path), "ссылка на месте передачи")
		}, "symbolic link"},
		"FIFO": {func(t *testing.T, path string) {
			require.NoErrorf(t, syscall.Mkfifo(path, 0o600), "FIFO на месте передачи")
		}, "не обычный файл"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, handoffFile)
			c.prepare(t, path)

			type result struct {
				found bool
				err   error
			}
			done := make(chan result, 1)
			go func() {
				_, found, err := takeHandoff(dir)
				done <- result{found, err}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: чтение передачи не обязано ждать", name)
			}

			require.Errorf(t, got.err, "%s: передача обязана отвергаться", name)
			assert.Truef(t, got.found, "%s: передача найдена", name)
			assert.NotContainsf(t, got.err.Error(), secret, "%s: значение в отказ не попадает: %v", name, got.err)
			// Путь каталога может нести тот же знак — сверяется текст после него.
			reason := strings.TrimPrefix(got.err.Error(), "передача окружения "+path)
			assert.NotContainsf(t, reason, mark, "%s: и знак значения тоже: %v", name, got.err)
			assert.Containsf(t, reason, c.reason, "%s: отказ называет причину: %v", name, got.err)
			entries, err := os.ReadDir(dir)
			require.NoErrorf(t, err, "каталог передачи читается")
			assert.Emptyf(t, entries, "%s: отвергнутая передача удаляется: %v", name, entries)
		})
	}
}

// write — подготовка случая: файл передачи с содержимым body.
func write(body string) func(t *testing.T, path string) {
	return func(t *testing.T, path string) {
		t.Helper()
		require.NoErrorf(t, os.WriteFile(path, []byte(body), 0o600), "файл передачи записывается")
	}
}

// Сигнал не дошёл, и снимок удаляется: иначе его подхватил бы следующий
// SIGHUP, посланный не подкомандой reload. Удаление, которое не вышло, не
// глотается — отказ называет и сигнал, и оставшийся файл: удалить его
// оператору придётся самому. Файл, которого уже нет, отказом не считается.
func TestHandOffReportsHandoffLeftAfterFailedSignal(t *testing.T) {
	errSignal := errors.New("процесса нет")
	cases := map[string]struct {
		// replace — что делает с файлом передачи «сигнал» до отказа.
		replace func(t *testing.T, path string)
		left    bool
	}{
		"файл удалён": {replace: func(*testing.T, string) {}},
		"файла уже нет": {replace: func(t *testing.T, path string) {
			require.NoErrorf(t, os.Remove(path), "файл передачи убран")
		}},
		// Непустой каталог на месте файла не удаляется и от root: так
		// отказ удаления воспроизводится без прав.
		"удалить не вышло": {replace: func(t *testing.T, path string) {
			require.NoErrorf(t, os.Remove(path), "файл передачи убран")
			require.NoErrorf(t, os.MkdirAll(filepath.Join(path, "inside"), 0o700), "непустой каталог на месте файла")
		}, left: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, handoffFile)

			err := HandOff(dir, []string{"BSPUSH_TENANT_A_KEY=k"}, func() error {
				c.replace(t, path)
				return errSignal
			})

			require.ErrorIsf(t, err, errSignal, "%s: отказ называет недошедший сигнал: %v", name, err)
			if !c.left {
				assert.NotContainsf(t, err.Error(), "не удалена", "%s: удалять нечего, отказ — только сигнал: %v", name, err)
				assert.NoFileExistsf(t, path, "%s: снимок не остаётся", name)
				return
			}
			var removal *fs.PathError
			require.ErrorAsf(t, err, &removal, "%s: отказ несёт причину удаления: %v", name, err)
			assert.Equalf(t, path, removal.Path, "%s: причина — удаление файла передачи: %v", name, err)
			assert.Containsf(t, err.Error(), "передача окружения не удалена", "%s: и называет её: %v", name, err)
		})
	}
}
