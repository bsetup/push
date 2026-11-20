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

// fifo — именованный канал на месте файла пары: открытие его на чтение ждёт
// писателя без срока. Уборка открывает канал на запись и будит читателя, если
// проверка всё же его открыла: иначе горутина проверки осталась бы висеть до
// конца прогона.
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

// within исполняет check и ждёт его итога не дольше пяти секунд: зависшая
// проверка — провал теста, а не зависший прогон.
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

// Файл пары, который не обычный файл, отвергается проверкой без чтения: FIFO
// на месте сертификата или ключа повесил бы подкоманды config и reload и
// ExecStartPre, а каталог отказывал бы невнятно.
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

// Перечитывание пару не загружает (ReloadEnv), но предупреждение о хосте
// облачного арендатора, не покрытом сертификатом (NFR-35), читает её файл и
// тоже не ждёт FIFO: перечитывание работающего процесса не виснет, а
// непрочитанная пара предупреждения не даёт.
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
