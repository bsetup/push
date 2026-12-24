package config

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Уборка будит читателя FIFO, если проверка открыла его на чтение.
func fifo(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fullchain.pem")
	require.NoErrorf(t, syscall.Mkfifo(path, 0o600), "FIFO на месте файла пары")
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
	return path
}

func within(t *testing.T, what string, check func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- check() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: проверка не вернулась за 5 с — файл пары читается без срока", what)
		return nil
	}
}

func TestPairFromNonRegularFileIsRefusedWithoutWaiting(t *testing.T) {
	cert, key := tlsPair(t)
	pipe := fifo(t)
	cases := map[string][2]string{
		"сертификат — FIFO":    {pipe, key},
		"ключ — FIFO":          {cert, pipe},
		"сертификат — каталог": {t.TempDir(), key},
	}
	for name, pair := range cases {
		t.Run(name, func(t *testing.T) {
			err := within(t, name, func() error {
				_, _, err := Parse([]byte(listenerWithTLS(pair[0], pair[1])), noEnv)
				return err
			})

			require.Errorf(t, err, "%s: пара обязана отвергаться", name)
			assert.Containsf(t, err.Error(), "listener[0].tls", "отказ называет слушателя: %v", err)
			assert.Containsf(t, err.Error(), "не обычный файл", "отказ называет причину: %v", err)
		})
	}
}

func TestCertificateWarningSkipsNonRegularPairWithoutWaiting(t *testing.T) {
	_, key := tlsPair(t)
	src := cloudMain + "[[tenant]]\nid = \"b\"\nkey = \"" + key32 + "-b\"\nclient_id = \"" + cloudClientB + "\"\n" +
		"hosts = [\"other.example\"]\n" + listenerAt("0.0.0.0:8443", `"sub"`) + withTLS(fifo(t), key)
	file := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(file, []byte(src), 0o600))

	var warnings []string
	err := within(t, "перечитывание", func() error {
		var err error
		_, warnings, err = ReloadEnv(file, noEnv, nil)
		return err
	})

	require.NoErrorf(t, err, "перечитывание оставляет пару слушателю: %v", err)
	assert.Falsef(t, hasWarning(warnings, "не покрыт сертификатом"),
		"непрочитанная пара не даёт предупреждения о хосте: %q", warnings)
}
