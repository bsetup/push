package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncBuffer — потокобезопасный буфер: serve пишет лог из горутины Run,
// тест читает из своей.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Критерий шага 1: serve поднимает процесс, применяет конфиг, ждёт сигнала и
// по SIGTERM завершается с кодом 0, оставляя в json-логе запись о начале и
// конце остановки — и валидный JSON на каждой строке.
func TestServeStopsWithZeroOnSigterm(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[security]
key = "k"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`)
	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- run([]string{"serve", "-config", path}, out, errOut) }()

	require.Eventuallyf(t, func() bool { return strings.Contains(out.String(), "процесс запущен") },
		5*time.Second, 10*time.Millisecond, "serve обязан сообщить о запуске записью «процесс запущен»")

	require.NoErrorf(t, syscall.Kill(os.Getpid(), syscall.SIGTERM), "отправка SIGTERM самому себе")

	select {
	case code := <-done:
		require.Zerof(t, code, "по SIGTERM serve обязан выйти с кодом 0, stderr: %q, лог: %q", errOut.String(), out.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("serve не завершился за 5 секунд после SIGTERM, лог: %q", out.String())
	}

	assert.Containsf(t, out.String(), "остановка начата", "лог обязан фиксировать начало остановки: %q", out.String())
	assert.Containsf(t, out.String(), "остановка завершена", "лог обязан фиксировать конец остановки: %q", out.String())
	for i, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		assert.Truef(t, json.Valid([]byte(line)), "строка %d лога не является валидным JSON: %q", i, line)
	}
}
