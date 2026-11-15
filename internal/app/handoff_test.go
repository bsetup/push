package app

import (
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
